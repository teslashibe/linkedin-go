package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

const feedShares = apiBase + "/contentcreation/normShares"
const FeedImageBytes = 10 << 20
const FeedTextLimit = 3000

type FeedImage struct {
	Data    []byte
	AltText string
}

// FeedDraft is a personal feed post. Explicit choices prevent an omitted or
// misspelled audience from accidentally making a post public.
type FeedDraft struct {
	Text, Audience, Comments string
	Images                   []FeedImage
}

type FeedPost struct {
	URN, ActivityURN, Text, Audience, Comments, Reaction string
	Own                                                  bool
	Images                                               int
}

// FeedImageInfo bounds decoding before a caller commits storage or uploads.
// Reject images that only have a valid header.
func FeedImageInfo(data []byte) (format string, width, height int, err error) {
	if len(data) == 0 || len(data) > FeedImageBytes {
		return "", 0, 0, ErrInvalidParams
	}
	cfg, format, e := image.DecodeConfig(bytes.NewReader(data))
	if e != nil || (format != "png" && format != "jpeg") || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 24000000 {
		return "", 0, 0, ErrInvalidParams
	}
	if _, _, e := image.Decode(bytes.NewReader(data)); e != nil {
		return "", 0, 0, ErrInvalidParams
	}
	return format, cfg.Width, cfg.Height, nil
}

var feedComments = map[string]string{"anyone": "ALL", "connections": "CONNECTIONS", "disabled": "NONE"}

func (d FeedDraft) Validate() error {
	if (d.Audience != "connections" && d.Audience != "anyone") || feedComments[d.Comments] == "" || len(d.Images) > 20 || validateOutreachText(d.Text, FeedTextLimit) != nil || strings.ContainsRune(d.Text, 0) {
		return ErrInvalidParams
	}
	total := 0
	for _, f := range d.Images {
		total += len(f.Data)
		if total > FeedImageBytes || !utf8.ValidString(f.AltText) || UTF16Length(f.AltText) > 1000 || strings.ContainsRune(f.AltText, 0) {
			return ErrInvalidParams
		}
		if _, _, _, err := FeedImageInfo(f.Data); err != nil {
			return err
		}
	}
	return nil
}
func (c *Client) feedSender(ctx context.Context, expected string) error {
	if expected != "" && c.VerifiedMemberURN() == expected {
		return nil
	}
	_, e := c.requireSender(ctx, expected)
	return e
}

func (c *Client) uploadFeedImage(ctx context.Context, f FeedImage) (string, error) {
	_, format, _ := image.DecodeConfig(bytes.NewReader(f.Data))
	file := MessageFile{Name: "image." + format, MediaType: "image/" + format, Data: f.Data}
	payload, _ := json.Marshal(map[string]any{"mediaUploadType": "IMAGE_SHARING", "filename": file.Name, "fileSize": len(file.Data)})
	raw, _, e := c.makeWriteRequest(ctx, apiBase+"/voyagerVideoDashMediaUploadMetadata?action=upload", payload)
	if e != nil {
		return "", uploadFailure("register", e)
	}
	asset, src, headers, why := parseUploadMetadata(raw)
	if why != "" {
		return "", &FileUploadError{Step: "register", Reason: why, Cause: ErrParseFailed}
	}
	u, e := url.Parse(src)
	if e != nil || u.Host != "www.linkedin.com" || !strings.HasPrefix(u.Path, "/dms-uploads/") || strings.Contains(u.Path, "..") || u.Fragment != "" {
		return "", &FileUploadError{Step: "register", Reason: "upload_url", Cause: ErrParseFailed}
	}
	if e = c.putUpload(ctx, src, headers, file, nil); e != nil {
		return "", e
	}
	return asset, nil
}

func feedText(text string) map[string]any { return map[string]any{"text": text, "attributes": []any{}} }
func validShare(urn string) bool {
	_, err := canonicalPostReference(urn)
	return err == nil && !strings.HasPrefix(urn, "urn:li:activity:")
}

func shareReceipt(body []byte, headers http.Header, expected, text string) (string, error) {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil || hasErrorEnvelope(obj) {
		return "", unknownReceiptReason(writeUnknownFeedReceipt)
	}
	data, ok := obj["data"].(map[string]any)
	if !ok {
		data = obj
	}
	if hasErrorEnvelope(data) {
		return "", unknownReceiptReason(writeUnknownFeedReceipt)
	}
	id := ""
	for _, v := range []string{headers.Get("X-RestLi-Id"), firstString(data, "urn"), firstString(data, "shareUrn"), firstString(data, "entityUrn")} {
		if !validShare(v) {
			continue
		}
		if id != "" && v != id || expected != "" && v != expected {
			return "", unknownReceiptReason(writeUnknownFeedReceipt)
		}
		id = v
	}
	if id == "" {
		return "", unknownReceiptReason(writeUnknownFeedReceipt)
	}
	for _, key := range []string{"commentaryV2", "commentary"} {
		if m, ok := data[key].(map[string]any); ok && m["text"] != text {
			return "", unknownReceiptReason(writeUnknownFeedReceipt)
		}
	}
	return id, nil
}

// PublishFeedPost returns the provider's creation receipt. Call ReadFeedPost
// for an independent read. Never resubmit after an uncertain receipt.
func (c *Client) PublishFeedPost(ctx context.Context, sender string, d FeedDraft) (string, error) {
	if err := d.Validate(); err != nil {
		return "", err
	}
	if err := c.feedSender(ctx, sender); err != nil {
		return "", err
	}
	media := make([]map[string]any, 0, len(d.Images))
	for _, f := range d.Images {
		id, err := c.uploadFeedImage(ctx, f)
		if err != nil {
			return "", err
		}
		m := map[string]any{"category": "IMAGE", "mediaUrn": id, "tapTargets": []any{}}
		if f.AltText != "" {
			m["altText"] = f.AltText
		}
		media = append(media, m)
	}
	payload, _ := json.Marshal(map[string]any{"postState": "PUBLISHED", "origin": "FEED", "commentaryV2": feedText(d.Text),
		"visibleToConnectionsOnly": d.Audience == "connections", "externalAudienceProviders": []any{}, "allowedCommentersScope": feedComments[d.Comments], "media": media})
	body, h, err := c.makeWriteRequest(ctx, feedShares, payload)
	if err != nil {
		return "", err
	}
	return shareReceipt(body, h, "", d.Text)
}

func (c *Client) editResource(ctx context.Context, resource string, patch map[string]any) ([]byte, http.Header, error) {
	b, _ := json.Marshal(map[string]any{"patch": map[string]any{"$set": patch}})
	return c.doWriteAs(ctx, http.MethodPost, resource, b, nil, func(h map[string]string) {
		c.applyVoyagerHeaders(h, resource, true)
		h["x-restli-method"] = "PARTIAL_UPDATE"
	}, true)
}
func (c *Client) removeResource(ctx context.Context, resource string) error {
	b, _, e := c.doWriteAs(ctx, http.MethodDelete, resource, nil, nil, func(h map[string]string) { c.applyVoyagerHeaders(h, resource, true); h["x-restli-method"] = "DELETE" }, true)
	if e != nil {
		return e
	}
	if len(b) > 0 {
		var obj map[string]any
		if json.Unmarshal(b, &obj) != nil || hasErrorEnvelope(obj) {
			return unknownReceiptReason(writeUnknownFeedReceipt)
		}
	}
	return nil
}

var ErrFeedConflict = errors.New("linkedin: feed item changed or belongs to another author")

// Mutations target an owned, freshly observed share, never a reshare's source.
// A stale preview cannot overwrite the text of a newer version.
func (c *Client) checkOwnPost(ctx context.Context, sender, urn, before string) error {
	if !validShare(urn) || before == "" {
		return ErrInvalidParams
	}
	p, err := c.ReadFeedPost(ctx, sender, urn)
	if err != nil {
		return err
	}
	if !p.Own || p.URN != urn || p.Text != before {
		return ErrFeedConflict
	}
	return nil
}
func (c *Client) EditFeedPost(ctx context.Context, sender, urn, before, text string) error {
	if before == text || validateOutreachText(text, FeedTextLimit) != nil || strings.ContainsRune(text, 0) {
		return ErrInvalidParams
	}
	if err := c.checkOwnPost(ctx, sender, urn, before); err != nil {
		return err
	}
	_, _, e := c.editResource(ctx, feedShares+"/"+url.QueryEscape(urn), map[string]any{"commentaryV2": feedText(text)})
	if e != nil && !errors.Is(e, ErrWriteUnknown) {
		return e
	}
	// A successful partial update can answer with an empty JSON object.
	after, e := c.ReadFeedPost(ctx, sender, urn)
	if e != nil || !after.Own || after.URN != urn || after.Text != text {
		return unknownReceiptReason(writeUnknownFeedReceipt)
	}
	return nil
}
func (c *Client) DeleteFeedPost(ctx context.Context, sender, urn, before string) error {
	if err := c.checkOwnPost(ctx, sender, urn, before); err != nil {
		return err
	}
	if err := c.removeResource(ctx, feedShares+"/"+url.QueryEscape(urn)); err != nil {
		return err
	}
	_, err := c.ReadFeedPost(ctx, sender, urn)
	if !errors.Is(err, ErrNotFound) {
		return unknownReceiptReason(writeUnknownFeedReceipt)
	}
	return nil
}
