package linkedin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Withdraw fixtures are cleaned from the smore-agents#803 capture of 2026-12-07:
// every name, profile id, vanity name and invitation id is a placeholder, and
// UUID stands for an id the page generates.
const withdrawInvitationURN = "urn:li:fsd_invitation:7000000000000000001"

func withdrawParams() WithdrawInvitationParams {
	return WithdrawInvitationParams{
		ExpectedSenderURN:   "urn:li:fsd_profile:SELF",
		RecipientURN:        "urn:li:fsd_profile:RECIPIENT",
		RecipientProfileURL: "https://www.linkedin.com/in/recipient",
		InvitationURN:       withdrawInvitationURN,
	}
}

func withdrawFixture(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func rscResponse(req *http.Request, status int, body string) *http.Response {
	r := response(req, status, body)
	r.Header.Set("Content-Type", "application/octet-stream")
	return r
}

// withdrawServer answers the sender, profile and relationship reads, hands each
// confirmation dialog to dialog and every other POST, the withdrawals it counts
// as writes, to post. The relationship reads after once a withdrawal ran.
type withdrawServer struct {
	before, after, profile string
	dialog, post           func(*http.Request) (*http.Response, error)
	dialogs, writes        atomic.Int32
	mu                     sync.Mutex
	requests               []*http.Request
	bodies                 [][]byte
}

func newWithdrawServer(t *testing.T) *withdrawServer {
	return &withdrawServer{
		before:  withdrawFixture(t, "withdraw_relationship_pending.json"),
		after:   withdrawFixture(t, "withdraw_relationship_available.json"),
		profile: withdrawFixture(t, "withdraw_profile.json"),
		dialog: func(req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, "0:{}\n"), nil
		},
		post: func(req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, withdrawFixture(t, "withdraw_invitation_success.rsc")), nil
		},
	}
}

func (s *withdrawServer) client() *Client {
	return offlineClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPost:
			body, _ := io.ReadAll(req.Body)
			s.mu.Lock()
			s.requests, s.bodies = append(s.requests, req), append(s.bodies, body)
			s.mu.Unlock()
			if strings.HasSuffix(req.URL.Path, "/actions/navigation") {
				s.dialogs.Add(1)
				return s.dialog(req)
			}
			s.writes.Add(1)
			return s.post(req)
		case strings.HasSuffix(req.URL.Path, "/graphql"):
			return response(req, 200, s.profile), nil
		case strings.Contains(req.URL.Path, "MemberRelationships/"):
			if s.writes.Load() > 0 {
				return response(req, 200, s.after), nil
			}
			return response(req, 200, s.before), nil
		}
		return fixtureRead(req, 2), nil
	})
}

func TestWithdrawInvitationSendsCapturedRequestOnceAndReadsBackAvailable(t *testing.T) {
	s := newWithdrawServer(t)
	c := s.client()
	if _, err := c.GetMe(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, err := c.GetMemberRelationship(context.Background(), "urn:li:fsd_profile:RECIPIENT")
	if err != nil || before.InvitationState != "pending" {
		t.Fatalf("before=%+v err=%v", before, err)
	}
	receipt, err := c.WithdrawConnectionInvitation(context.Background(), withdrawParams())
	if err != nil {
		t.Fatal(err)
	}
	if receipt.InvitationURN != withdrawInvitationURN || receipt.RecipientURN != "urn:li:fsd_profile:RECIPIENT" {
		t.Fatalf("receipt=%+v", receipt)
	}
	if s.dialogs.Load() != 1 || s.writes.Load() != 1 || len(s.requests) != 2 {
		t.Fatalf("dialogs=%d writes=%d", s.dialogs.Load(), s.writes.Load())
	}
	const screen = "com.linkedin.sdui.flagshipnav.mynetwork.invitations.WithdrawConfirmationDialog"
	for i, want := range []struct {
		path, page, instance, fixture string
		query                         map[string]string
	}{
		{"/flagship-web/rsc-action/actions/navigation", "d_flagship3_people_sent_invitations", "", "withdraw_dialog_request.json", map[string]string{"screenId": screen, "sduiid": screen}},
		{"/flagship-web/rsc-action/actions/server-request", "d_flagship3_people_invitations_withdraw_friction", "undefined", "withdraw_invitation_request.json", map[string]string{"sduiid": "com.linkedin.sdui.requests.mynetwork.addaWithdrawInvitation"}},
	} {
		req := s.requests[i]
		if req.URL.Host != "www.linkedin.com" || req.URL.Path != want.path {
			t.Fatalf("url=%s", req.URL)
		}
		for name, value := range want.query {
			if req.URL.Query().Get(name) != value {
				t.Fatalf("query %s=%q", name, req.URL.Query().Get(name))
			}
		}
		tracking := req.Header.Get("x-li-page-instance-tracking-id")
		if raw, err := base64.StdEncoding.DecodeString(tracking); err != nil || len(raw) != 16 {
			t.Fatalf("tracking id %q", tracking)
		}
		for name, value := range map[string]string{
			"Accept": "*/*", "Content-Type": "application/json", "Csrf-Token": "fixture", "Origin": "https://www.linkedin.com",
			"Referer": "https://www.linkedin.com/mynetwork/invitation-manager/sent/", "x-li-rsc-stream": "true",
			"x-li-sdui-synced-flags": `{"messengerNile":false}`, "x-li-anchor-page-key": want.page,
			"x-li-page-instance": "urn:li:page:" + want.page + ";" + tracking, "x-li-application-version": "0.2.9088",
		} {
			if got := req.Header.Get(name); got != value {
				t.Errorf("%s: %s=%q want %q", want.path, name, got, value)
			}
		}
		if got := req.Header.Get("x-li-application-instance"); got == "" || want.instance != "" && got != want.instance {
			t.Errorf("%s: application instance %q", want.path, got)
		}
		// Voyager's headers are what LinkedIn's SDUI endpoint was sent when it answered 500.
		for _, name := range []string{"x-restli-protocol-version", "x-li-pem-metadata", "x-li-lang", "Idempotency-Key", "X-Idempotency-Key"} {
			if got := req.Header.Get(name); got != "" {
				t.Errorf("%s: sent %s=%q", want.path, name, got)
			}
		}
		generated := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`)
		var got, wanted any
		if err := json.Unmarshal(generated.ReplaceAll(s.bodies[i], []byte("UUID")), &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(withdrawFixture(t, want.fixture)), &wanted); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, wanted) {
			t.Errorf("%s: body differs from the capture:\n%s", want.path, s.bodies[i])
		}
	}
	if !strings.Contains(s.requests[0].Header.Get("x-li-layout-tree"), "InvitationManagerSent#0") || s.requests[1].Header.Get("x-li-layout-tree") != "" {
		t.Error("layout tree belongs to the dialog request only")
	}
	if raw, err := base64.StdEncoding.DecodeString(s.requests[1].URL.Query().Get("parentSpanId")); err != nil || len(raw) != 8 {
		t.Errorf("parentSpanId %q", s.requests[1].URL.Query().Get("parentSpanId"))
	}
	after, err := c.GetMemberRelationship(context.Background(), "urn:li:fsd_profile:RECIPIENT")
	if err != nil || after.InvitationState != "available" {
		t.Fatalf("after=%+v err=%v", after, err)
	}
	// A repeat reads first and finds nothing to withdraw: no second write.
	if _, err := c.WithdrawConnectionInvitation(context.Background(), withdrawParams()); !errors.Is(err, ErrInvitationNotPending) || s.writes.Load() != 1 {
		t.Fatalf("repeat writes=%d err=%v", s.writes.Load(), err)
	}
}

func TestWithdrawInvitationRefusesBeforeAnyWrite(t *testing.T) {
	const prefix = `{"data":{"entityUrn":"urn:li:fsd_memberRelationship:RECIPIENT","memberRelationshipUnion":`
	for _, tc := range []struct {
		name         string
		params       func(*WithdrawInvitationParams)
		relationship string
		status       int
		profile      string
		want         error
	}{
		{name: "voyager invitation form", params: func(p *WithdrawInvitationParams) { p.InvitationURN = "urn:li:invitation:7000000000000000001" }, want: ErrInvalidParams},
		{name: "non-numeric invitation id", params: func(p *WithdrawInvitationParams) { p.InvitationURN = "urn:li:fsd_invitation:INVITE" }, want: ErrInvalidParams},
		{name: "empty invitation id", params: func(p *WithdrawInvitationParams) { p.InvitationURN = "urn:li:fsd_invitation:" }, want: ErrInvalidParams},
		{name: "overlong invitation id", params: func(p *WithdrawInvitationParams) {
			p.InvitationURN = "urn:li:fsd_invitation:" + strings.Repeat("7", 21)
		}, want: ErrInvalidParams},
		{name: "missing invitation", params: func(p *WithdrawInvitationParams) { p.InvitationURN = "" }, want: ErrInvalidParams},
		{name: "recipient URN", params: func(p *WithdrawInvitationParams) { p.RecipientURN = "urn:li:member:1" }, want: ErrInvalidParams},
		{name: "profile URL", params: func(p *WithdrawInvitationParams) { p.RecipientProfileURL = "https://evillinkedin.com/in/recipient" }, want: ErrInvalidParams},
		{name: "sender changed", params: func(p *WithdrawInvitationParams) { p.ExpectedSenderURN = "urn:li:fsd_profile:OTHER" }, want: ErrSenderIdentityMismatch},
		{name: "recipient is sender", params: func(p *WithdrawInvitationParams) { p.RecipientURN = "urn:li:fsd_profile:SELF" }, want: ErrInvalidParams},
		{name: "connected", relationship: prefix + `{"*connection":"urn:li:fsd_connection:CONNECTION"}},"included":[{"entityUrn":"urn:li:fsd_connection:CONNECTION","connectedMember":"urn:li:fsd_profile:RECIPIENT"}]}`, want: ErrAlreadyConnected},
		{name: "available", relationship: prefix + `{"noConnection":{"memberDistance":"DISTANCE_2","invitationUnion":{"noInvitation":{}}}}}}`, want: ErrInvitationNotPending},
		{name: "a different invitation pending", relationship: prefix + `{"noConnection":{"invitationUnion":{"*invitation":"urn:li:fsd_invitation:7000000000000000002"}}}},"included":[{"entityUrn":"urn:li:fsd_invitation:7000000000000000002","invitationState":"PENDING"}]}`, want: ErrInvitationNotPending},
		{name: "invitation not pending", relationship: prefix + `{"noConnection":{"invitationUnion":{"*invitation":"urn:li:fsd_invitation:7000000000000000001"}}}},"included":[{"entityUrn":"urn:li:fsd_invitation:7000000000000000001","invitationState":"ACCEPTED"}]}`, want: ErrEligibilityUnknown},
		{name: "unknown", relationship: prefix + `{}}}`, want: ErrEligibilityUnknown},
		{name: "relationship missing", status: 404, want: ErrEligibilityUnknown},
		{name: "contradictory relationship", relationship: prefix + `{"*connection":"urn:li:fsd_connection:CONNECTION","noConnection":{}}}}`, want: ErrParseFailed},
		{name: "profile is someone else", profile: `{"included":[{"$type":"com.linkedin.voyager.dash.identity.profile.Profile","entityUrn":"urn:li:fsd_profile:OTHER","publicIdentifier":"recipient","firstName":"Fixture"}]}`, want: ErrRecipientIdentityMismatch},
		{name: "profile vanity differs", profile: `{"included":[{"$type":"com.linkedin.voyager.dash.identity.profile.Profile","entityUrn":"urn:li:fsd_profile:RECIPIENT","publicIdentifier":"other","firstName":"Fixture"}]}`, want: ErrRecipientIdentityMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newWithdrawServer(t)
			if tc.relationship != "" {
				s.before = tc.relationship
			}
			if tc.profile != "" {
				s.profile = tc.profile
			}
			c := s.client()
			if tc.status != 0 {
				inner := c.httpClient.Transport
				c.httpClient.Transport = outreachTransport(func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.URL.Path, "MemberRelationships/") {
						return response(req, tc.status, `{}`), nil
					}
					return inner.RoundTrip(req)
				})
			}
			p := withdrawParams()
			if tc.params != nil {
				tc.params(&p)
			}
			receipt, err := c.WithdrawConnectionInvitation(context.Background(), p)
			if !errors.Is(err, tc.want) || receipt != nil || s.writes.Load() != 0 || s.dialogs.Load() != 0 {
				t.Fatalf("writes=%d receipt=%+v err=%v", s.writes.Load(), receipt, err)
			}
			if IsWriteUnknown(err) {
				t.Fatal("pre-write refusal reported as unknown")
			}
		})
	}
}

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (failingBody) Close() error             { return nil }

func TestWithdrawInvitationOutcomesSendOnePostAndNeverRetry(t *testing.T) {
	success := func(t *testing.T) string { return withdrawFixture(t, "withdraw_invitation_success.rsc") }
	for _, tc := range []struct {
		name    string
		post    func(*testing.T, *http.Request) (*http.Response, error)
		timeout time.Duration
		want    error
		reason  string
	}{
		{name: "success", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, success(t)), nil
		}},
		{name: "plain JSON success", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return response(req, 200, strings.TrimPrefix(strings.SplitN(success(t), "\n", 2)[1], "0:")), nil
		}},
		{name: "listed errors", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, withdrawFixture(t, "withdraw_invitation_refused.rsc")), nil
		}, want: ErrWriteRejected},
		{name: "error toast", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, strings.ReplaceAll(success(t), "ToastPresetCategory_SUCCESS", "ToastPresetCategory_ERROR")), nil
		}, want: ErrWriteRejected},
		{name: "provider rejection status", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return response(req, 403, `{"status":403,"code":"FORBIDDEN"}`), nil
		}, want: ErrWriteRejected},
		{name: "timeout", timeout: 20 * time.Millisecond, post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}, want: ErrWriteUnknown, reason: "transport"},
		{name: "dropped connection", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		}, want: ErrWriteUnknown, reason: "transport"},
		{name: "dropped mid answer", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			r := rscResponse(req, 200, "")
			r.Body = failingBody{}
			return r, nil
		}, want: ErrWriteUnknown, reason: "response_body"},
		{name: "unreadable answer", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, `0:{"states":[`), nil
		}, want: ErrWriteUnknown, reason: "withdrawal_receipt"},
		{name: "empty answer", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, ""), nil
		}, want: ErrWriteUnknown, reason: "withdrawal_receipt"},
		{name: "no toast", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, `0:{"response":{"$type":"proto.sdui.responses.ServerRequestResponse","errors":[]}}`), nil
		}},
		{name: "errors missing", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, strings.Replace(success(t), `"errors":[],`, "", 1)), nil
		}, want: ErrWriteUnknown, reason: "withdrawal_receipt"},
		{name: "two responses", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			row := strings.SplitN(success(t), "\n", 2)[1]
			return rscResponse(req, 200, row+strings.Replace(row, "0:", "2:", 1)), nil
		}, want: ErrWriteUnknown, reason: "withdrawal_receipt"},
		{name: "HTML", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			r := response(req, 200, `<html>sign in</html>`)
			r.Header.Set("Content-Type", "text/html")
			return r, nil
		}, want: ErrWriteUnknown, reason: "response_content"},
		{name: "server error", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return response(req, 500, `{}`), nil
		}, want: ErrWriteUnknown, reason: "response_status"},
		{name: "redirect is not followed", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			r := response(req, 307, ``)
			r.Header.Set("Location", "https://www.linkedin.com/flagship-web/rsc-action/actions/server-request")
			return r, nil
		}, want: ErrWriteUnknown, reason: "response_status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newWithdrawServer(t)
			s.post = func(req *http.Request) (*http.Response, error) { return tc.post(t, req) }
			c := s.client()
			ctx := context.Background()
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			receipt, err := c.WithdrawConnectionInvitation(ctx, withdrawParams())
			if s.dialogs.Load() != 1 || s.writes.Load() != 1 {
				t.Fatalf("dialogs=%d writes=%d err=%v", s.dialogs.Load(), s.writes.Load(), err)
			}
			if tc.want == nil {
				if err != nil || receipt == nil || receipt.InvitationURN != withdrawInvitationURN {
					t.Fatalf("receipt=%+v err=%v", receipt, err)
				}
				return
			}
			if !errors.Is(err, tc.want) || receipt != nil {
				t.Fatalf("receipt=%+v err=%v", receipt, err)
			}
			if tc.want == ErrWriteRejected && IsWriteUnknown(err) {
				t.Fatalf("refusal reported as unknown: %v", err)
			}
			if errors.Is(err, ErrWithdrawalNotStarted) {
				t.Fatalf("a sent withdrawal reported as not started: %v", err)
			}
			if got := WriteUnknownReason(err); got != tc.reason {
				t.Fatalf("reason=%q want %q", got, tc.reason)
			}
		})
	}
}

// A dialog that fails sends no withdrawal, is never retried, and is never
// reported as an unknown write; a definite cause and the status are kept.
func TestWithdrawInvitationFailedDialogSendsNoWithdrawal(t *testing.T) {
	for name, tc := range map[string]struct {
		dialog func(*http.Request) (*http.Response, error)
		status int
		also   error
	}{
		"server error": {dialog: func(req *http.Request) (*http.Response, error) { return response(req, 500, `{}`), nil }, status: 500},
		"dropped":      {dialog: func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }},
		"refused":      {dialog: func(req *http.Request) (*http.Response, error) { return response(req, 403, `{}`), nil }, status: 403, also: ErrWriteRejected},
		"session lost": {dialog: func(req *http.Request) (*http.Response, error) { return response(req, 401, `{}`), nil }, status: 401, also: ErrUnauthorized},
		"rate limited": {dialog: func(req *http.Request) (*http.Response, error) { return response(req, 429, `{}`), nil }, status: 429, also: ErrRateLimited},
	} {
		t.Run(name, func(t *testing.T) {
			s := newWithdrawServer(t)
			s.dialog = tc.dialog
			receipt, err := s.client().WithdrawConnectionInvitation(context.Background(), withdrawParams())
			if !errors.Is(err, ErrWithdrawalNotStarted) || IsWriteUnknown(err) || receipt != nil || s.dialogs.Load() != 1 || s.writes.Load() != 0 {
				t.Fatalf("dialogs=%d writes=%d err=%v", s.dialogs.Load(), s.writes.Load(), err)
			}
			var outcome *WriteError
			if !errors.As(err, &outcome) || outcome.StatusCode != tc.status || tc.also != nil && !errors.Is(err, tc.also) {
				t.Fatalf("err=%#v", err)
			}
		})
	}
	// Stopped between the two requests: nothing was withdrawn either.
	s := newWithdrawServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	s.dialog = func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: req, Body: cancelOnClose{strings.NewReader("0:{}"), cancel}}, nil
	}
	if _, err := s.client().WithdrawConnectionInvitation(ctx, withdrawParams()); !errors.Is(err, ErrWithdrawalNotStarted) || IsWriteUnknown(err) || s.writes.Load() != 0 {
		t.Fatalf("writes=%d err=%v", s.writes.Load(), err)
	}
}

type cancelOnClose struct {
	io.Reader
	cancel context.CancelFunc
}

func (b cancelOnClose) Close() error { b.cancel(); return nil }

// x-li-track names the SDUI app with the offset in hours, and never invents a
// timezone or display the host did not supply.
func TestWithdrawTrackHeader(t *testing.T) {
	for _, tc := range []struct {
		profile BrowserProfile
		want    string
	}{
		{BrowserProfile{}, `{"clientVersion":"0.2.9088","deviceFormFactor":"DESKTOP","mpName":"web","mpVersion":"0.2.9088","osName":"web"}`},
		{BrowserProfile{TimezoneName: "America/Los_Angeles", TimezoneOffset: -480, DisplayDensity: 2, DisplayWidth: 3456, DisplayHeight: 2234},
			`{"clientVersion":"0.2.9088","deviceFormFactor":"DESKTOP","displayDensity":2,"displayHeight":2234,"displayWidth":3456,"mpName":"web","mpVersion":"0.2.9088","osName":"web","timezone":"America/Los_Angeles","timezoneOffset":-8}`},
	} {
		if got := sduiTrack(tc.profile); got != tc.want {
			t.Errorf("track=%s", got)
		}
	}
}

// Concurrent withdrawals on one client each dispatch at most one POST and the
// writes never overlap; the SDK never replays, so a host's single-flight rule
// is the only dedupe across calls.
func TestWithdrawInvitationConcurrentCallsNeverReplay(t *testing.T) {
	s := newWithdrawServer(t)
	var inFlight, maxInFlight atomic.Int32
	s.post = func(req *http.Request) (*http.Response, error) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		return nil, io.ErrUnexpectedEOF
	}
	c := s.client()
	const calls = 8
	var wg sync.WaitGroup
	errs := make([]error, calls)
	for i := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = c.WithdrawConnectionInvitation(context.Background(), withdrawParams())
		}()
	}
	wg.Wait()
	// Overlapping sender proofs on one client supersede each other, so some
	// calls stop before dispatch, and calls that read after a write find no
	// pending invitation. Every call that dispatched sent one POST.
	dispatched := int32(0)
	for i, err := range errs {
		switch {
		case IsWriteUnknown(err):
			dispatched++
		case errors.Is(err, ErrIdentityUnavailable), errors.Is(err, ErrInvitationNotPending):
		default:
			t.Fatalf("call %d err=%v", i, err)
		}
	}
	if dispatched == 0 || s.writes.Load() != dispatched {
		t.Fatalf("writes=%d dispatched=%d", s.writes.Load(), dispatched)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("writes overlapped on one session: %d", maxInFlight.Load())
	}
}

// The repository is public: withdraw fixtures hold placeholders only.
func TestWithdrawFixturesHoldNoRealIdentifiers(t *testing.T) {
	files, err := filepath.Glob("testdata/withdraw_*")
	if err != nil || len(files) < 5 {
		t.Fatalf("files=%v err=%v", files, err)
	}
	urn := regexp.MustCompile(`urn:li:[A-Za-z_]+:[^"\s,)]+`)
	allowed := map[string]bool{
		"urn:li:fsd_profile:RECIPIENT": true, "urn:li:fsd_memberRelationship:RECIPIENT": true,
		withdrawInvitationURN: true,
	}
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		lower := bytes.ToLower(body)
		for _, banned := range []string{"acoaa", "li_at", "jsessionid", "ajax:", "csrf", "cookie", "linkedin.com/in/", "bearer"} {
			if bytes.Contains(lower, []byte(banned)) {
				t.Fatalf("%s contains %q", file, banned)
			}
		}
		for _, found := range urn.FindAll(body, -1) {
			if !allowed[string(found)] {
				t.Fatalf("%s contains unexpected URN %s", file, found)
			}
		}
	}
}

// A failed dialog or withdrawal says what LinkedIn answered, but never a name
// or id of the sender or the recipient, though both are small-letter words
// here (smore-agents#1921).
func TestWithdrawInvitationAnswerTextDropsBothPeople(t *testing.T) {
	const answer = `{"status":500,"message":"This request can't be completed for fixture recipient (recipient) from sender, invitation 7000000000000000001 RECIPIENT."}`
	for name, fail := range map[string]func(*withdrawServer, func(*http.Request) (*http.Response, error)){
		"dialog":     func(s *withdrawServer, f func(*http.Request) (*http.Response, error)) { s.dialog = f },
		"withdrawal": func(s *withdrawServer, f func(*http.Request) (*http.Response, error)) { s.post = f },
	} {
		t.Run(name, func(t *testing.T) {
			s := newWithdrawServer(t)
			fail(s, func(req *http.Request) (*http.Response, error) { return response(req, 500, answer), nil })
			_, err := s.client().WithdrawConnectionInvitation(context.Background(), withdrawParams())
			text, ok := WriteAnswerText(err)
			if !ok || text != "message: This request can't be completed for _ from _ invitation _ status: 500" {
				t.Fatalf("text=%q ok=%t err=%v", text, ok, err)
			}
			if name == "dialog" != errors.Is(err, ErrWithdrawalNotStarted) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

// The withdrawal's top level names requestId, serverRequest, states and
// requestedArguments only. Its requestedArguments is a separate copy of the
// server request's with states, screenId and knownTemplateIds added, and the
// server request's keeps its own four keys (smore-agents#1923).
func TestWithdrawInvitationRequestShape(t *testing.T) {
	var body map[string]map[string]any
	raw := withdrawInvitationPayload("7000000000000000001", "urn:li:fsd_profile:RECIPIENT", &Profile{PublicID: "recipient", FirstName: "Fixture", LastName: "Person"})
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	topKeys := make(map[string]any, len(top))
	for k := range top {
		topKeys[k] = nil
	}
	if got := keys(topKeys); !reflect.DeepEqual(got, []string{"requestId", "requestedArguments", "serverRequest", "states"}) {
		t.Fatalf("top-level keys %v", got)
	}
	if string(top["states"]) != "[]" {
		t.Errorf("states %s", top["states"])
	}
	body = map[string]map[string]any{}
	for _, name := range []string{"serverRequest", "requestedArguments"} {
		var m map[string]any
		if err := json.Unmarshal(top[name], &m); err != nil {
			t.Fatal(err)
		}
		body[name] = m
	}
	inner, _ := body["serverRequest"]["requestedArguments"].(map[string]any)
	if got := keys(inner); !reflect.DeepEqual(got, []string{"$type", "payload", "requestMetadata", "requestedStateKeys"}) {
		t.Errorf("server request arguments keys %v", got)
	}
	outer := body["requestedArguments"]
	if got := keys(outer); !reflect.DeepEqual(got, []string{"$type", "knownTemplateIds", "payload", "requestMetadata", "requestedStateKeys", "screenId", "states"}) {
		t.Errorf("top-level arguments keys %v", got)
	}
	if outer["screenId"] != withdrawInvitationScreenID || !reflect.DeepEqual(outer["states"], []any{}) || !reflect.DeepEqual(outer["knownTemplateIds"], []any{}) {
		t.Errorf("top-level arguments additions %v %v %v", outer["screenId"], outer["states"], outer["knownTemplateIds"])
	}
	for _, key := range []string{"$type", "payload", "requestMetadata", "requestedStateKeys"} {
		if !reflect.DeepEqual(outer[key], inner[key]) {
			t.Errorf("%s differs between the two copies", key)
		}
	}
}

// ReadInvitationWithdrawal proves a withdrawal only for the one invitation the
// member's own relationship names, included once, WITHDRAWN and SENT. The
// member's state stays unknown either way, and the proof is never in its JSON.
func TestReadInvitationWithdrawal(t *testing.T) {
	const (
		rel   = `"entityUrn":"urn:li:fsd_memberRelationship:RECIPIENT"`
		union = `"memberRelationshipUnion":{"noConnection":{"memberDistance":"DISTANCE_2","invitationUnion":{"*invitation":"urn:li:fsd_invitation:7000000000000000001"}}}`
		entry = `{"entityUrn":"urn:li:fsd_invitation:7000000000000000001","invitationState":"WITHDRAWN","invitationType":"SENT"}`
	)
	body := func(data, included string) string { return `{"data":{` + data + `},"included":[` + included + `]}` }
	for name, tc := range map[string]struct {
		body, invitation string
		withdrawn        bool
		state, evidence  string
		err              error
	}{
		"withdrawn":          {body(rel+","+union, entry), withdrawInvitationURN, true, "unknown", "invitation_state_withdrawn", nil},
		"another invitation": {body(rel+","+union, entry), "urn:li:fsd_invitation:7000000000000000002", false, "unknown", "invitation_state_withdrawn", nil},
		"included twice":     {body(rel+","+union, entry+","+entry), withdrawInvitationURN, false, "unknown", "invitation_not_included", nil},
		"not included":       {body(rel+","+union, ""), withdrawInvitationURN, false, "unknown", "invitation_not_included", nil},
		"unbound resource":   {body(union, entry), withdrawInvitationURN, false, "unknown", "invitation_state_withdrawn", nil},
		"other member":       {body(`"entityUrn":"urn:li:fsd_memberRelationship:OTHER",`+union, entry), withdrawInvitationURN, false, "", "", ErrIdentityUnavailable},
		"pending":            {body(rel+","+union, strings.Replace(entry, "WITHDRAWN", "PENDING", 1)), withdrawInvitationURN, false, "pending", "", nil},
		"ignored":            {body(rel+","+union, strings.Replace(entry, "WITHDRAWN", "IGNORED", 1)), withdrawInvitationURN, false, "unknown", "invitation_state_ignored", nil},
		"received":           {body(rel+","+union, strings.Replace(entry, `"SENT"`, `"RECEIVED"`, 1)), withdrawInvitationURN, false, "unknown", "invitation_state_withdrawn", nil},
		"no type":            {body(rel+","+union, strings.Replace(entry, `,"invitationType":"SENT"`, "", 1)), withdrawInvitationURN, false, "unknown", "invitation_state_withdrawn", nil},
		"error entry":        {body(rel+","+union, strings.Replace(entry, `}`, `,"errors":[{"message":"x"}]}`, 1)), withdrawInvitationURN, false, "unknown", "invitation_state_withdrawn", nil},
		"no invitation":      {body(rel+`,"memberRelationshipUnion":{"noConnection":{"invitationUnion":{"noInvitation":{}}}}`, ""), withdrawInvitationURN, false, "available", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := newWithdrawServer(t)
			s.before = tc.body
			c := s.client()
			if _, err := c.GetMe(context.Background()); err != nil {
				t.Fatal(err)
			}
			member, withdrawn, err := c.ReadInvitationWithdrawal(context.Background(), "urn:li:fsd_profile:RECIPIENT", tc.invitation)
			if !errors.Is(err, tc.err) || err == nil && tc.err != nil {
				t.Fatalf("err=%v", err)
			}
			if err != nil {
				return
			}
			if withdrawn != tc.withdrawn || member.InvitationState != tc.state || member.InvitationEvidence != tc.evidence {
				t.Fatalf("withdrawn=%t member=%+v", withdrawn, member)
			}
			encoded, _ := json.Marshal(member)
			if strings.Contains(string(encoded), "fsd_invitation") || strings.Contains(strings.ToLower(string(encoded)), "withdrawn\":") {
				t.Errorf("member JSON %s", encoded)
			}
			if len(s.requests) != 0 {
				t.Errorf("%d writes", len(s.requests))
			}
		})
	}
	c := newWithdrawServer(t).client()
	for _, bad := range [][2]string{{"not-a-member", withdrawInvitationURN}, {"urn:li:fsd_profile:RECIPIENT", "urn:li:invitation:1"}, {"urn:li:fsd_profile:RECIPIENT", ""}} {
		if _, _, err := c.ReadInvitationWithdrawal(context.Background(), bad[0], bad[1]); !errors.Is(err, ErrInvalidParams) {
			t.Errorf("%v: err=%v", bad, err)
		}
	}
}
