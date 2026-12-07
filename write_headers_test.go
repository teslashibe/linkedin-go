package linkedin

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// Every Voyager write keeps exactly these headers, whichever entry point it
// uses. They are written out, not read from applyVoyagerHeaders, so a change to
// the shared write path shows here. URLs are the current callers'.
func TestVoyagerWriteHeadersUnchanged(t *testing.T) {
	const feed, messaging, groups = "urn:li:page:d_flagship3_feed;", "urn:li:page:d_flagship3_messaging;", "urn:li:page:d_flagship3_groups;"
	for _, tc := range []struct{ name, url, page, referer string }{
		{"invitation", apiBase + "/voyagerRelationshipsDashMemberRelationships?action=verifyQuotaAndCreateV2&decorationId=com.linkedin.voyager.dash.deco.relationships.InvitationCreationResultWithInvitee-2", feed, "feed"},
		{"comment", apiBase + "/voyagerSocialDashNormComments?decorationId=com.linkedin.voyager.dash.deco.social.NormComment-43", feed, "feed"},
		{"message", apiBase + "/voyagerMessagingDashMessengerMessages?action=createMessage", messaging, "feed"},
		{"media upload", apiBase + "/voyagerMediaUploadMetadata?action=upload", feed, "feed"},
		{"video upload", apiBase + "/voyagerVideoDashMediaUploadMetadata?action=upload", feed, "feed"},
		{"group join", apiBase + "/groups/groups/1/members?action=join", groups, "feed"},
		{"group leave", apiBase + "/groups/groups/1/members?action=leave", groups, "feed"},
		{"group post", apiBase + "/groups/groups/1/posts", groups, "feed"},
		{"conversation", apiBase + "/messaging/conversations?action=create", messaging, "messaging"},
		{"conversation event", apiBase + "/messaging/conversations/1/events?action=create", messaging, "messaging"},
	} {
		for entry, write := range map[string]func(*Client) error{
			"guarded": func(c *Client) error {
				_, _, err := c.makeGuardedWriteRequest(context.Background(), tc.url, []byte(`{}`), func() error { return nil })
				return err
			},
			"plain": func(c *Client) error {
				_, _, err := c.makeWriteRequest(context.Background(), tc.url, []byte(`{}`))
				return err
			},
			"post": func(c *Client) error {
				_, err := c.makePostRequest(context.Background(), tc.url, []byte(`{}`))
				return err
			},
		} {
			var got http.Header
			c := offlineClient(func(req *http.Request) (*http.Response, error) {
				got = req.Header.Clone()
				return response(req, 200, `{}`), nil
			})
			c.browser = MacChromePT()
			if err := write(c); err != nil {
				t.Fatalf("%s %s: %v", tc.name, entry, err)
			}
			got.Del("Cookie") // the session's own, not the write path's
			want := map[string]string{
				"User-Agent":                "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36",
				"Accept":                    "application/vnd.linkedin.normalized+json+2.1",
				"Accept-Language":           "en-US,en;q=0.9",
				"Accept-Encoding":           "gzip",
				"Csrf-Token":                "fixture",
				"X-Li-Lang":                 "en_US",
				"X-Restli-Protocol-Version": "2.0.0",
				"X-Li-Track":                `{"clientVersion":"1.13.36120","mpVersion":"1.13.36120","osName":"web","timezoneOffset":-420,"timezone":"America/Los_Angeles","deviceFormFactor":"DESKTOP","mpName":"voyager-web","displayDensity":2,"displayWidth":1728,"displayHeight":1117}`,
				"X-Li-Page-Instance":        tc.page + processBrowseID,
				"Sec-Ch-Ua":                 `"Chromium";v="136", "Google Chrome";v="136", "Not.A/Brand";v="99"`,
				"Sec-Ch-Ua-Mobile":          "?0",
				"Sec-Ch-Ua-Platform":        `"macOS"`,
				"Sec-Fetch-Dest":            "empty",
				"Sec-Fetch-Mode":            "cors",
				"Sec-Fetch-Site":            "same-origin",
				"Referer":                   "https://www.linkedin.com/" + tc.referer + "/",
				"Origin":                    "https://www.linkedin.com",
				"Content-Type":              "application/json; charset=UTF-8",
				"X-Li-Pem-Metadata":         "Voyager - Messaging=write",
			}
			flat := map[string]string{}
			for name, values := range got {
				flat[name] = strings.Join(values, "\n")
			}
			if !maps.Equal(flat, want) {
				t.Errorf("%s %s headers changed:\n got %v\nwant %v", tc.name, entry, flat, want)
			}
		}
	}
}

// The withdrawal's own headers go through the same guard and no-replay path: a
// guard that refuses sends nothing, and no failure is ever sent twice.
func TestWriteRequestAsKeepsGuardAndNeverReplays(t *testing.T) {
	refused := errors.New("guard refused")
	answer := func(status int) outreachTransport {
		return func(req *http.Request) (*http.Response, error) {
			r := response(req, status, `{}`)
			r.Header.Set("Location", withdrawInvitationURL)
			return r, nil
		}
	}
	for name, tc := range map[string]struct {
		guard  error
		answer outreachTransport
		writes int32
		want   error
	}{
		"guard refuses":      {refused, answer(200), 0, refused},
		"success":            {nil, answer(200), 1, nil},
		"temporary redirect": {nil, answer(307), 1, ErrWriteUnknown},
		"permanent redirect": {nil, answer(308), 1, ErrWriteUnknown},
		"server error":       {nil, answer(500), 1, ErrWriteUnknown},
		"unavailable":        {nil, answer(503), 1, ErrWriteUnknown},
		"rate limited":       {nil, answer(429), 1, ErrRateLimited},
		"session lost":       {nil, answer(401), 1, ErrUnauthorized},
		"dropped connection": {nil, func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }, 1, ErrWriteUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			var writes, guards atomic.Int32
			c := offlineClient(func(req *http.Request) (*http.Response, error) {
				writes.Add(1)
				if req.GetBody != nil || req.Header.Get("x-li-rsc-stream") != "true" || req.Header.Get("x-restli-protocol-version") != "" {
					t.Errorf("replayable body or wrong headers: %v", req.Header)
				}
				return tc.answer(req)
			})
			_, _, err := c.makeWriteRequestAs(context.Background(), withdrawInvitationURL, []byte(`{}`), func() error { guards.Add(1); return tc.guard },
				func(headers map[string]string) { c.applySDUIHeaders(headers, withdrawDialogPageKey, "undefined") })
			if !errors.Is(err, tc.want) || writes.Load() != tc.writes || guards.Load() == 0 {
				t.Fatalf("writes=%d guards=%d err=%v", writes.Load(), guards.Load(), err)
			}
		})
	}
}
