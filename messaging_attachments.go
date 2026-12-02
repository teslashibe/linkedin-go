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

// FileUploadError carries the failed upload step and HTTP status. It unwraps
// to ErrFileUploadFailed and, when LinkedIn gave a definite answer such as a
// rate limit, to that cause too. It never unwraps to ErrWriteUnknown, because
// no message was dispatched.
type FileUploadError struct {
	Step       string // "register" or "upload"
	StatusCode int
	Cause      error
}

func (e *FileUploadError) Error() string {
	return fmt.Sprintf("%v (%s, HTTP %d)", ErrFileUploadFailed, e.Step, e.StatusCode)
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

// uploadMessageFile follows the web client's two steps: register the file
// for a messaging attachment, then PUT its bytes to the single upload URL.
func (c *Client) uploadMessageFile(ctx context.Context, f MessageFile, guard func() error) (uploadedFile, error) {
	payload, _ := json.Marshal(map[string]any{
		"mediaUploadType": "MESSAGING_FILE_ATTACHMENT", "fileSize": len(f.Data), "filename": f.Name,
	})
	body, _, err := c.makeGuardedWriteRequest(ctx, apiBase+"/voyagerVideoDashMediaUploadMetadata?action=upload", payload, guard)
	if err != nil {
		return uploadedFile{}, uploadFailure("register", err)
	}
	asset, uploadURL, headers, ok := parseUploadMetadata(body)
	if !ok {
		return uploadedFile{}, &FileUploadError{Step: "register", Cause: ErrParseFailed}
	}
	if err := c.putUpload(ctx, uploadURL, headers, f, guard); err != nil {
		return uploadedFile{}, err
	}
	return uploadedFile{AssetURN: asset, URL: uploadURL, Name: f.Name, MediaType: f.MediaType, ByteSize: len(f.Data)}, nil
}

func uploadFailure(step string, err error) error {
	var outcome *WriteError
	if errors.As(err, &outcome) {
		return &FileUploadError{Step: step, StatusCode: outcome.StatusCode, Cause: outcome.Cause}
	}
	return &FileUploadError{Step: step, Cause: err}
}

// parseUploadMetadata reads the asset URN, a LinkedIn-hosted HTTPS upload URL
// and any upload headers from the registration answer, under data.value or
// value. A multipart upload or a URL off LinkedIn is refused.
func parseUploadMetadata(body []byte) (asset, uploadURL string, headers map[string]string, ok bool) {
	var root struct {
		Data  struct{ Value *uploadMetadata } `json:"data"`
		Value *uploadMetadata                 `json:"value"`
	}
	if json.Unmarshal(body, &root) != nil {
		return "", "", nil, false
	}
	value := root.Data.Value
	if value == nil {
		value = root.Value
	}
	if value == nil || !strings.HasPrefix(value.URN, "urn:li:digitalmediaAsset:") || len(value.URN) == len("urn:li:digitalmediaAsset:") {
		return "", "", nil, false
	}
	if value.Type != "" && value.Type != "SINGLE" {
		return "", "", nil, false
	}
	if !linkedInUploadURL(value.SingleUploadURL) {
		return "", "", nil, false
	}
	return value.URN, value.SingleUploadURL, value.SingleUploadHeaders, true
}

type uploadMetadata struct {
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
		return &FileUploadError{Step: "upload", Cause: err}
	}
	release := c.acquireRequestSlot(ctx)
	if release == nil {
		return &FileUploadError{Step: "upload", Cause: mapCtxErr(ctx.Err())}
	}
	defer release()
	if err := c.gateBeforeRequest(ctx); err != nil {
		return &FileUploadError{Step: "upload", Cause: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(f.Data))
	if err != nil {
		return &FileUploadError{Step: "upload", Cause: ErrInvalidParams}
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
			return &FileUploadError{Step: "upload", Cause: err}
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		var denied *RequestGateError
		if errors.As(err, &denied) {
			return &FileUploadError{Step: "upload", Cause: denied}
		}
		return &FileUploadError{Step: "upload", Cause: ErrRequestFailed}
	}
	defer resp.Body.Close()
	c.absorbSetCookies(resp)
	c.observeResponse(http.MethodPut, resp)
	_, _ = readResponseBodyLimit(resp, rejectionBodyLimit)
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return &FileUploadError{Step: "upload", StatusCode: resp.StatusCode, Cause: ErrRateLimited}
	case resp.StatusCode == http.StatusUnauthorized:
		return &FileUploadError{Step: "upload", StatusCode: resp.StatusCode, Cause: ErrUnauthorized}
	default:
		return &FileUploadError{Step: "upload", StatusCode: resp.StatusCode, Cause: ErrWriteRejected}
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
