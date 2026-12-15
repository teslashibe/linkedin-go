package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func validateOutreachText(text string, limit int) error {
	if !utf8.ValidString(text) || strings.TrimSpace(text) == "" || UTF16Length(text) > limit {
		return ErrInvalidParams
	}
	return nil
}

func (c *Client) requireSender(ctx context.Context, expected string) (*Profile, error) {
	want, err := CanonicalMemberURN(expected)
	if err != nil {
		return nil, err
	}
	me, err := c.GetMe(ctx)
	if err != nil {
		return nil, err
	}
	if me.URN != want {
		return nil, ErrSenderIdentityMismatch
	}
	return me, nil
}

// makeWriteRequest sends exactly one POST. Safe warm-up reads finish before the
// dispatch boundary. Redirects, recovery and HTTP failures never replay a write.
func (c *Client) makeWriteRequest(ctx context.Context, requestURL string, payload []byte) ([]byte, http.Header, error) {
	return c.makeGuardedWriteRequest(ctx, requestURL, payload, nil)
}

func (c *Client) makeGuardedWriteRequest(ctx context.Context, requestURL string, payload []byte, guard func() error) ([]byte, http.Header, error) {
	return c.makeWriteRequestAs(ctx, requestURL, payload, guard, func(headers map[string]string) {
		c.applyVoyagerHeaders(headers, requestURL, true)
	})
}

// makeWriteRequestAs is the one write path, with the headers of the LinkedIn
// web surface being written to. Every error but a *WriteError precedes dispatch.
func (c *Client) makeWriteRequestAs(ctx context.Context, requestURL string, payload []byte, guard func() error, apply func(map[string]string)) ([]byte, http.Header, error) {
	if guard != nil {
		ctx = context.WithValue(ctx, preparedWriteGuardKey{}, guard)
	}
	if c.auth.LiAt == "" || c.auth.CSRF == "" {
		return nil, nil, ErrInvalidAuth
	}
	if err := c.checkCooldown(); err != nil {
		return nil, nil, err
	}
	release := c.acquireRequestSlot(ctx)
	if release == nil {
		return nil, nil, mapCtxErr(ctx.Err())
	}
	defer release()
	if err := c.warmUp(ctx); err != nil {
		return nil, nil, err
	}
	if err := c.gateBeforeRequest(ctx); err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, ErrInvalidParams
	}
	// Disallow transport or redirect replay, including a 307/308 with a body.
	req.GetBody = nil
	headers := map[string]string{}
	apply(headers)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Del("Idempotency-Key")
	req.Header.Del("X-Idempotency-Key")
	hc := *c.httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if ctx.Err() != nil {
		return nil, nil, mapCtxErr(ctx.Err())
	}
	if guard != nil {
		if err := guard(); err != nil {
			return nil, nil, err
		}
	}
	started := time.Now()
	resp, err := hc.Do(req)
	if err != nil {
		var denied *RequestGateError
		if errors.As(err, &denied) {
			return nil, nil, denied
		}
		return nil, nil, &WriteError{Cause: ErrWriteUnknown, unknownReason: writeUnknownTransport}
	}
	defer resp.Body.Close()
	c.absorbSetCookies(resp)
	observation := c.observeResponse(http.MethodPost, resp)
	var body []byte
	failed := resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated
	if failed {
		// A failed write's answer is read bounded, and kept only as its shape.
		body, err = readResponseBodyLimit(resp, rejectionBodyLimit+1)
		if resp.StatusCode == http.StatusTooManyRequests {
			observation.Diagnostics = rejectionDiagnostics(body, resp.Header.Get("Content-Type"), requestURL, time.Since(started), err)
		}
	} else {
		body, err = readResponseBody(resp)
	}
	var shape *WriteBodyShape
	if failed {
		value := writeBodyShape(body, err)
		shape = &value
		if len(body) > rejectionBodyLimit {
			body = body[:rejectionBodyLimit]
		}
	}
	if err != nil {
		return nil, nil, withAnswerText(ctx, &WriteError{StatusCode: resp.StatusCode, Cause: ErrWriteUnknown, Observation: observation, unknownReason: writeUnknownResponseBody, Answer: shape}, body)
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") || detectRestrictionInBody(body) != nil {
			return nil, nil, &WriteError{StatusCode: resp.StatusCode, Cause: ErrWriteUnknown, Observation: observation, unknownReason: writeUnknownResponseContent}
		}
		return body, resp.Header.Clone(), nil
	}
	cause := error(ErrWriteUnknown)
	wait := observation.RetryAt.Sub(observation.ObservedAt)
	if observation.RetryAt.IsZero() {
		wait = 0
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		cause = ErrUnauthorized
	case http.StatusTooManyRequests:
		cause = ErrRateLimited
		rejection, reason, code := providerRejection(body)
		observation.ProviderReason, observation.ServiceErrorCode, observation.ProviderCode = reason, code, providerCode(body)
		if reason == "write_rejected" {
			observation.ProviderReason = "rate_limited"
		} else {
			cause = errors.Join(ErrRateLimited, rejection)
		}
	case http.StatusNotFound:
		cause = ErrNotFound
	case http.StatusBadRequest, http.StatusForbidden, http.StatusConflict, http.StatusUnprocessableEntity:
		cause, observation.ProviderReason, observation.ServiceErrorCode = providerRejection(body)
		observation.ProviderCode = providerCode(body)
	}
	c.storeResponse(observation)
	return nil, nil, withAnswerText(ctx, &WriteError{StatusCode: resp.StatusCode, RetryAfter: wait, Cause: cause, Observation: observation, unknownReason: writeUnknownResponseStatus, Answer: shape}, body)
}

// writeBodyShape measures a failed answer without keeping any of it.
func writeBodyShape(body []byte, readErr error) WriteBodyShape {
	const most = 1000
	shape := WriteBodyShape{Bytes: min(len(body), rejectionBodyLimit+1), Truncated: len(body) > rejectionBodyLimit}
	if shape.Truncated {
		body = body[:rejectionBodyLimit]
	}
	trimmed := bytes.TrimSpace(body)
	responses := func(value any) {
		row, _ := value.(map[string]any)
		response, _ := row["response"].(map[string]any)
		if response == nil {
			response = row
		}
		if response["$type"] != "proto.sdui.responses.ServerRequestResponse" {
			return
		}
		shape.SDUIResponses = min(shape.SDUIResponses+1, most)
		if listed, ok := response["errors"].([]any); ok {
			shape.SDUIErrors = min(shape.SDUIErrors+len(listed), most)
		}
	}
	switch {
	case len(trimmed) == 0:
		shape.Format = "empty"
	case trimmed[0] == '<':
		shape.Format = "html"
	case json.Valid(trimmed):
		shape.Format = "json"
		var value any
		_ = json.Unmarshal(trimmed, &value)
		responses(value)
	default:
		shape.Format = "other"
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			i := bytes.IndexByte(line, ':')
			if i <= 0 || !rscRowID(line[:i]) {
				continue
			}
			shape.Format = "rsc"
			shape.RSCRows = min(shape.RSCRows+1, most)
			row := line[i+1:]
			if len(row) > 0 && row[0] == 'E' {
				shape.RSCErrorRows = min(shape.RSCErrorRows+1, most)
				continue
			}
			var value any
			if json.Unmarshal(row, &value) == nil {
				responses(value)
			}
		}
	}
	_ = readErr // a read that broke off is shaped by what arrived
	return shape
}

func writeRejection(body []byte) error {
	err, _, _ := providerRejection(body)
	return err
}

func unknownReceipt() error { return &WriteError{Cause: ErrWriteUnknown} }

func unknownReceiptReason(reason string) error {
	return &WriteError{Cause: ErrWriteUnknown, unknownReason: reason}
}

// IsWriteUnknown reports a dispatched write whose success cannot be established.
func IsWriteUnknown(err error) bool { return errors.Is(err, ErrWriteUnknown) }

// WriteAnswerTextLimit is the most of a failed write's answer WriteAnswerText
// returns, in bytes.
const WriteAnswerTextLimit = 512

// answeredWrite is a failed write's *WriteError with the answer text built from
// LinkedIn's answer. It holds only that text, never the body; errors.As still
// finds the *WriteError beneath it.
type answeredWrite struct {
	err  *WriteError
	text string
}

func (e *answeredWrite) Error() string { return e.err.Error() }
func (e *answeredWrite) Unwrap() error { return e.err }

// WriteAnswerText returns the answer text of a write LinkedIn answered with an
// HTTP status other than 200 or 201 (smore-agents#1921). It keeps only what is
// known to be harmless: from JSON the status and error code fields and the
// words of a message, from a React stream the words of an error row's message,
// from HTML or plain text the words of the visible text. A word is kept only
// when it is small letters, or one of a few fixed capitalised words; every
// other word becomes "_". The names and ids of the people a call names are
// dropped first. At most WriteAnswerTextLimit bytes. ok is false when there was
// no such answer, or nothing of it was kept.
func WriteAnswerText(err error) (text string, ok bool) {
	var answered *answeredWrite
	if errors.As(err, &answered) && answered.text != "" {
		return answered.text, true
	}
	return "", false
}

type answerKnownKey struct{}

// withAnswerKnown names, for the writes made with ctx, the values of the people
// they concern (names, profile address, member id, invitation id, email). An
// answer text never holds one, in any case.
func withAnswerKnown(ctx context.Context, values ...string) context.Context {
	known := []string{}
	for _, value := range values {
		if value = strings.Join(strings.Fields(value), " "); utf8.RuneCountInString(value) >= 2 {
			known = append(known, value)
		}
	}
	return context.WithValue(ctx, answerKnownKey{}, known)
}

// withAnswerText adds the answer text of body to err. body is not kept.
func withAnswerText(ctx context.Context, err *WriteError, body []byte) error {
	known, _ := ctx.Value(answerKnownKey{}).([]string)
	text := writeAnswerText(body, known)
	if text == "" {
		return err
	}
	return &answeredWrite{err: err, text: text}
}

var (
	answerHiddenElements = regexp.MustCompile(`(?is)<script\b.*?(?:</script\s*>|$)|<style\b.*?(?:</style\s*>|$)|<!--.*?(?:-->|$)`)
	answerTags           = regexp.MustCompile(`(?s)<[^>]*(?:>|$)`)
	answerCodeValue      = regexp.MustCompile(`^[A-Za-z][A-Za-z_.]{0,63}$`)
	answerWord           = regexp.MustCompile(`^[a-z]+(?:[.,:;!'][a-z]*)?$`)
	// answerCapitalWords are the capitalised words an answer keeps.
	answerCapitalWords = map[string]bool{
		"This": true, "The": true, "Please": true, "Error": true, "Request": true, "LinkedIn": true,
		"Something": true, "Sorry": true, "We": true, "You": true, "Your": true, "It": true, "A": true, "An": true,
		"Bad": true, "Internal": true, "Server": true, "Service": true, "Unavailable": true, "Not": true, "Found": true,
		"Forbidden": true, "Unauthorized": true, "Invalid": true, "Too": true, "Many": true, "Requests": true,
		"Try": true, "Sign": true, "In": true, "Gateway": true, "Timeout": true,
	}
	// answerCodeFields are the JSON fields whose bounded value is kept.
	answerCodeFields = []string{"status", "code", "serviceErrorCode", "errorCode", "errorDetailType", "exceptionClass"}
)

// writeAnswerText builds the answer text of body (sec-smore's design for
// smore-agents#1921). Only the parts named here are read; nothing else of body
// reaches the text.
func writeAnswerText(body []byte, known []string) string {
	if len(body) > rejectionBodyLimit {
		body = body[:rejectionBodyLimit]
	}
	trimmed := bytes.TrimSpace(body)
	parts := []string{}
	switch {
	case len(trimmed) == 0:
		return ""
	case json.Valid(trimmed):
		decoder := json.NewDecoder(bytes.NewReader(trimmed))
		decoder.UseNumber()
		var value any
		if decoder.Decode(&value) == nil {
			parts = answerJSON(value, known, parts)
		}
	case trimmed[0] == '<':
		text := answerHiddenElements.ReplaceAllString(string(trimmed), " ")
		text = html.UnescapeString(answerTags.ReplaceAllString(text, " "))
		parts = append(parts, answerWords(text, known))
	case answerRSC(trimmed):
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			i := bytes.IndexByte(line, ':')
			if i <= 0 || !rscRowID(line[:i]) || len(line) < i+2 || line[i+1] != 'E' {
				continue
			}
			var row map[string]any
			if json.Unmarshal(line[i+2:], &row) == nil {
				if message, ok := row["message"].(string); ok {
					parts = append(parts, "message: "+answerWords(message, known))
				}
			}
		}
	default:
		parts = append(parts, answerWords(string(trimmed), known))
	}
	text := strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
	if text == "_" {
		return ""
	}
	// The cut comes last, at a word's end, so it never leaves part of a value.
	for len(text) > WriteAnswerTextLimit {
		cut := strings.LastIndexByte(text[:WriteAnswerTextLimit+1], ' ')
		if cut <= 0 {
			return ""
		}
		text = text[:cut]
	}
	return text
}

// answerRSC reports a React server components stream: some line is a row.
func answerRSC(body []byte) bool {
	for _, line := range bytes.Split(body, []byte("\n")) {
		if i := bytes.IndexByte(line, ':'); i > 0 && rscRowID(line[:i]) {
			return true
		}
	}
	return false
}

// answerJSON keeps, at any depth and in key order, the bounded code fields and
// the words of each message.
func answerJSON(value any, known []string, parts []string) []string {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			parts = answerJSON(item, known, parts)
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			field := v[key]
			switch {
			case key == "message":
				if message, ok := field.(string); ok {
					parts = append(parts, "message: "+answerWords(message, known))
					continue
				}
			case slices.Contains(answerCodeFields, key):
				if code, ok := answerCode(field, known); ok {
					parts = append(parts, key+": "+code)
					continue
				}
			}
			parts = answerJSON(field, known, parts)
		}
	}
	return parts
}

// answerCode is a code field's value when it is a whole number of up to six
// digits or a short dotted name that is none of the known values.
func answerCode(value any, known []string) (string, bool) {
	switch v := value.(type) {
	case json.Number:
		s := v.String()
		if len(s) <= 6 && strings.Trim(s, "0123456789") == "" {
			return s, true
		}
	case string:
		if answerCodeValue.MatchString(v) && answerDropKnown(v, known) == v {
			return v, true
		}
	}
	return "", false
}

// answerDropKnown removes every known value from text, ignoring case.
func answerDropKnown(text string, known []string) string {
	for _, value := range known {
		text = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(value)).ReplaceAllString(text, " _ ")
	}
	return text
}

// answerWords keeps a word of text only when it is up to 20 small letters with
// at most one . , : ; ! or ' at its end or inside, or a fixed capitalised word.
// Every other run of words becomes one "_".
func answerWords(text string, known []string) string {
	words := []string{}
	for _, word := range strings.Fields(answerDropKnown(text, known)) {
		letters := strings.TrimRight(word, ".,:;!'")
		keep := answerWord.MatchString(word) && len(word) <= 21 && len(strings.Trim(word, ".,:;!'")) <= 20 ||
			answerCapitalWords[letters] && len(word)-len(letters) <= 1
		switch {
		case keep:
			words = append(words, word)
		case len(words) == 0 || words[len(words)-1] != "_":
			words = append(words, "_")
		}
	}
	return strings.Join(words, " ")
}
