package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Conservative application limits for files on a message. They are not claims
// about LinkedIn's own maximums, which are unverified.
const (
	MessageFileLimit       = 3
	MessageFileMaxBytes    = 10 << 20
	MessageFilesMaxBytes   = 10 << 20
	MessageFileNameMaxRune = 200
)

// MessageFile is one file sent with a direct or in-thread message. MediaType
// is a bare MIME type such as text/csv. The host decides which types it
// allows; the SDK checks only that the file is well formed and in the caps.
type MessageFile struct {
	Name      string
	MediaType string
	Data      []byte
}

var (
	// ErrFileTooLarge refuses a file or a set of files over the caps before
	// any request is made.
	ErrFileTooLarge = errors.New("linkedin: message file is too large")
	// ErrFileUploadFailed means a file upload did not complete. No message
	// was sent: the SDK never sends the text without its files.
	ErrFileUploadFailed = errors.New("linkedin: message file upload failed; no message was sent")
)

// FileUploadError carries the failed upload step, the HTTP status and a
// bounded reason. It unwraps to ErrFileUploadFailed and, when LinkedIn gave a
// definite answer such as a rate limit, to that cause too. It never unwraps
// to ErrWriteUnknown, because no message was dispatched. No field holds a
// URL path, a token, a header value, file bytes or response text.
type FileUploadError struct {
	Step       string // "register" or "upload"
	StatusCode int
	Cause      error
	// Reason is one of FileUploadReasons.
	Reason string
	// Endpoint names the registration endpoint last tried: "media" or
	// "video_dash".
	Endpoint string
	// UploadHost is the upload URL's host, when registration answered one.
	UploadHost string
	// Observation is LinkedIn's answer to a refused registration: status,
	// rate-limit headers and LinkedIn's own error codes, never its text.
	Observation ResponseObservation
}

// FileUploadReasons are the bounded reasons a FileUploadError carries.
var FileUploadReasons = []string{"refused", "not_found", "unauthorized", "rate_limited", "server_error",
	"no_asset", "upload_url", "multipart", "bad_response", "transport", "host_refused", "cooldown", "unclassified"}

func (e *FileUploadError) Error() string {
	return fmt.Sprintf("%v (%s, HTTP %d, %s)", ErrFileUploadFailed, e.Step, e.StatusCode, e.Reason)
}

// Detail is a one-line, bounded description for logs and diagnostics:
// step, status, reason, endpoint, upload host and LinkedIn's error codes.
func (e *FileUploadError) Detail() string {
	parts := []string{"step=" + e.Step, fmt.Sprintf("status=%d", e.StatusCode), "reason=" + e.Reason}
	if e.Endpoint != "" {
		parts = append(parts, "endpoint="+e.Endpoint)
	}
	if e.UploadHost != "" {
		parts = append(parts, "upload_host="+e.UploadHost)
	}
	if o := e.Observation.Sanitized(); o.StatusCode != 0 {
		if o.ServiceErrorCode != "" {
			parts = append(parts, "service_error_code="+o.ServiceErrorCode)
		}
		if o.ProviderCode != "" {
			parts = append(parts, "provider_code="+o.ProviderCode)
		}
		if o.ProviderReason != "" {
			parts = append(parts, "provider_reason="+o.ProviderReason)
		}
		if o.RequestID != "" {
			parts = append(parts, "request_id="+o.RequestID)
		}
	}
	return strings.Join(parts, " ")
}

// statusReason is the bounded reason for an HTTP status.
func statusReason(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "unauthorized"
	case status == http.StatusNotFound:
		return "not_found"
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status >= 500:
		return "server_error"
	case status >= 400:
		return "refused"
	}
	return "unclassified"
}

func (e *FileUploadError) Unwrap() []error {
	if e.Cause == nil || errors.Is(e.Cause, ErrWriteUnknown) {
		return []error{ErrFileUploadFailed}
	}
	return []error{ErrFileUploadFailed, e.Cause}
}

// uploadedFile is a file LinkedIn accepted, ready to name in createMessage.
type uploadedFile struct {
	AssetURN  string
	URL       string
	Name      string
	MediaType string
	ByteSize  int
}

func (f uploadedFile) renderContent() map[string]any {
	return map[string]any{"file": map[string]any{
		"assetUrn": f.AssetURN, "byteSize": f.ByteSize, "mediaType": f.MediaType, "name": f.Name, "url": f.URL,
	}}
}

// validateMessageFiles checks count, size, name and type before any request.
func validateMessageFiles(files []MessageFile) error {
	if len(files) > MessageFileLimit {
		return ErrInvalidParams
	}
	total := 0
	for _, f := range files {
		if len(f.Data) == 0 || !validMessageFileName(f.Name) || !validMediaType(f.MediaType) {
			return ErrInvalidParams
		}
		if len(f.Data) > MessageFileMaxBytes {
			return ErrFileTooLarge
		}
		total += len(f.Data)
	}
	if total > MessageFilesMaxBytes {
		return ErrFileTooLarge
	}
	return nil
}

func validMessageFileName(name string) bool {
	if !utf8.ValidString(name) || strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > MessageFileNameMaxRune {
		return false
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validMediaType(value string) bool {
	parsed, params, err := mime.ParseMediaType(value)
	return err == nil && len(params) == 0 && parsed == value && strings.Contains(value, "/")
}

// uploadMessageFiles registers and uploads each file in order. Any failure
// stops before the message is sent.
func (c *Client) uploadMessageFiles(ctx context.Context, files []MessageFile, guard func() error) ([]uploadedFile, error) {
	out := make([]uploadedFile, 0, len(files))
	for _, f := range files {
		uploaded, err := c.uploadMessageFile(ctx, f, guard)
		if err != nil {
			return nil, err
		}
		out = append(out, uploaded)
	}
	return out, nil
}

// registrationEndpoints are tried in order: the messaging media endpoint,
// then the dash media endpoint. Only a 400 or 404 moves on to the next; a
// registration creates nothing a recipient sees.
var registrationEndpoints = []struct{ name, path string }{
	{"media", "/voyagerMediaUploadMetadata?action=upload"},
	{"video_dash", "/voyagerVideoDashMediaUploadMetadata?action=upload"},
}

// uploadMessageFile follows the web client's two steps: register the file
// for a messaging attachment, then PUT its bytes to the single upload URL.
func (c *Client) uploadMessageFile(ctx context.Context, f MessageFile, guard func() error) (uploadedFile, error) {
	payload, _ := json.Marshal(map[string]any{
		"mediaUploadType": "MESSAGING_FILE_ATTACHMENT", "fileSize": len(f.Data), "filename": f.Name,
	})
	var body []byte
	var failure *FileUploadError
	endpoint := ""
	for _, e := range registrationEndpoints {
		endpoint = e.name
		var err error
		body, _, err = c.makeGuardedWriteRequest(ctx, apiBase+e.path, payload, guard)
		if err == nil {
			failure = nil
			break
		}
		failure = uploadFailure("register", err)
		failure.Endpoint = e.name
		if failure.StatusCode != http.StatusBadRequest && failure.StatusCode != http.StatusNotFound {
			break
		}
	}
	if failure != nil {
		return uploadedFile{}, failure
	}
	asset, uploadURL, headers, reason := parseUploadMetadata(body)
	if reason != "" {
		return uploadedFile{}, &FileUploadError{Step: "register", Cause: ErrParseFailed, Reason: reason, Endpoint: endpoint, UploadHost: uploadHost(uploadURL)}
	}
	if err := c.putUpload(ctx, uploadURL, headers, f, guard); err != nil {
		var upload *FileUploadError
		if errors.As(err, &upload) {
			upload.Endpoint, upload.UploadHost = endpoint, uploadHost(uploadURL)
		}
		return uploadedFile{}, err
	}
	return uploadedFile{AssetURN: asset, URL: uploadURL, Name: f.Name, MediaType: f.MediaType, ByteSize: len(f.Data)}, nil
}

func uploadFailure(step string, err error) *FileUploadError {
	var outcome *WriteError
	if errors.As(err, &outcome) {
		reason := statusReason(outcome.StatusCode)
		if outcome.StatusCode == 0 {
			reason = "transport"
		}
		return &FileUploadError{Step: step, StatusCode: outcome.StatusCode, Cause: outcome.Cause, Reason: reason, Observation: outcome.Observation}
	}
	var denied *RequestGateError
	switch {
	case errors.As(err, &denied):
		return &FileUploadError{Step: step, Cause: err, Reason: "host_refused"}
	case errors.Is(err, ErrInCooldown):
		return &FileUploadError{Step: step, Cause: err, Reason: "cooldown"}
	}
	return &FileUploadError{Step: step, Cause: err, Reason: "unclassified"}
}

// uploadHost is an upload URL's host only, never its path or query.
func uploadHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || len(u.Hostname()) > 253 {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// parseUploadMetadata reads the asset URN, a LinkedIn-hosted HTTPS upload URL
// and any upload headers from the registration answer: under data.value,
// value, data itself, or the included entity data.*value names. A multipart
// upload or a URL off LinkedIn is refused. reason is "" on success, or the
// bounded reason it was refused; uploadURL is set whenever one was read.
func parseUploadMetadata(body []byte) (asset, uploadURL string, headers map[string]string, reason string) {
	var root struct {
		Data struct {
			Value *uploadMetadata `json:"value"`
			Ref   string          `json:"*value"`
			uploadMetadata
		} `json:"data"`
		Value    *uploadMetadata  `json:"value"`
		Included []uploadMetadata `json:"included"`
	}
	if json.Unmarshal(body, &root) != nil {
		return "", "", nil, "bad_response"
	}
	var value *uploadMetadata
	switch {
	case root.Data.Value != nil:
		value = root.Data.Value
	case root.Value != nil:
		value = root.Value
	case root.Data.URN != "":
		value = &root.Data.uploadMetadata
	case root.Data.Ref != "":
		for i := range root.Included {
			if root.Included[i].EntityURN == root.Data.Ref || root.Included[i].URN == root.Data.Ref {
				value = &root.Included[i]
				break
			}
		}
	}
	if value == nil {
		return "", "", nil, "bad_response"
	}
	if !strings.HasPrefix(value.URN, "urn:li:digitalmediaAsset:") || len(value.URN) == len("urn:li:digitalmediaAsset:") {
		return "", value.SingleUploadURL, nil, "no_asset"
	}
	if value.Type != "" && value.Type != "SINGLE" {
		return "", value.SingleUploadURL, nil, "multipart"
	}
	if !linkedInUploadURL(value.SingleUploadURL) {
		return "", value.SingleUploadURL, nil, "upload_url"
	}
	return value.URN, value.SingleUploadURL, value.SingleUploadHeaders, ""
}

type uploadMetadata struct {
	EntityURN           string            `json:"entityUrn"`
	URN                 string            `json:"urn"`
	Type                string            `json:"type"`
	SingleUploadURL     string            `json:"singleUploadUrl"`
	SingleUploadHeaders map[string]string `json:"singleUploadHeaders"`
}

// linkedInUploadURL keeps the session cookies on LinkedIn's own hosts.
func linkedInUploadURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "www.linkedin.com" || strings.HasSuffix(host, ".linkedin.com")
}

// putUpload sends the file bytes once. Like a write, it never replays.
func (c *Client) putUpload(ctx context.Context, uploadURL string, extra map[string]string, f MessageFile, guard func() error) error {
	if err := c.checkCooldown(); err != nil {
		return &FileUploadError{Step: "upload", Cause: err, Reason: "cooldown"}
	}
	release := c.acquireRequestSlot(ctx)
	if release == nil {
		return &FileUploadError{Step: "upload", Cause: mapCtxErr(ctx.Err()), Reason: "transport"}
	}
	defer release()
	if err := c.gateBeforeRequest(ctx); err != nil {
		return &FileUploadError{Step: "upload", Cause: err, Reason: "host_refused"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(f.Data))
	if err != nil {
		return &FileUploadError{Step: "upload", Cause: ErrInvalidParams, Reason: "upload_url"}
	}
	req.GetBody = nil
	req.ContentLength = int64(len(f.Data))
	req.Header.Set("User-Agent", c.browser.UserAgent)
	req.Header.Set("csrf-token", c.sessionCSRF())
	req.Header.Set("Origin", "https://www.linkedin.com")
	req.Header.Set("Referer", "https://www.linkedin.com/messaging/")
	req.Header.Set("Content-Type", f.MediaType)
	for name, value := range extra {
		if safeUploadHeader(name, value) {
			req.Header.Set(name, value)
		}
	}
	hc := *c.httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if guard != nil {
		if err := guard(); err != nil {
			return &FileUploadError{Step: "upload", Cause: err, Reason: "host_refused"}
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		var denied *RequestGateError
		if errors.As(err, &denied) {
			return &FileUploadError{Step: "upload", Cause: denied, Reason: "host_refused"}
		}
		// The host's transport may refuse the upload host before any byte
		// leaves; its error is kept beside ErrRequestFailed so it can say so.
		return &FileUploadError{Step: "upload", Cause: errors.Join(ErrRequestFailed, err), Reason: "transport"}
	}
	defer resp.Body.Close()
	c.absorbSetCookies(resp)
	c.observeResponse(http.MethodPut, resp)
	_, _ = readResponseBodyLimit(resp, rejectionBodyLimit)
	reason := statusReason(resp.StatusCode)
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return &FileUploadError{Step: "upload", StatusCode: resp.StatusCode, Cause: ErrRateLimited, Reason: reason}
	case resp.StatusCode == http.StatusUnauthorized:
		return &FileUploadError{Step: "upload", StatusCode: resp.StatusCode, Cause: ErrUnauthorized, Reason: reason}
	default:
		return &FileUploadError{Step: "upload", StatusCode: resp.StatusCode, Cause: ErrWriteRejected, Reason: reason}
	}
}

// safeUploadHeader passes only the headers an upload URL may ask for. Cookies,
// hosts and auth are never taken from a response.
func safeUploadHeader(name, value string) bool {
	if strings.ContainsAny(name+value, "\r\n") {
		return false
	}
	switch strings.ToLower(name) {
	case "media-type-family", "content-type", "x-li-upload-token":
		return true
	}
	return strings.HasPrefix(strings.ToLower(name), "x-amz-")
}

// renderContentUnions returns the createMessage file entries, or an empty list.
func renderContentUnions(files []uploadedFile) []any {
	out := make([]any, 0, len(files))
	for _, f := range files {
		out = append(out, f.renderContent())
	}
	return out
}

// filesEchoed reports whether the createMessage answer names every uploaded
// asset. A message sent with files whose answer omits one has an unknown
// outcome: the text may have gone without the file.
func filesEchoed(value map[string]any, files []uploadedFile) bool {
	if len(files) == 0 {
		return true
	}
	seen := map[string]bool{}
	for _, key := range []string{"renderContentUnions", "renderContent"} {
		items, _ := value[key].([]any)
		for _, item := range items {
			entry, _ := item.(map[string]any)
			file, _ := entry["file"].(map[string]any)
			if asset, ok := file["assetUrn"].(string); ok {
				seen[asset] = true
			}
		}
	}
	for _, f := range files {
		if !seen[f.AssetURN] {
			return false
		}
	}
	return true
}
