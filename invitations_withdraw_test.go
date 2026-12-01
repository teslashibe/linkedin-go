package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Withdraw fixtures are cleaned from the smore-agents#799 capture: every name,
// profile id, vanity name and invitation id is a placeholder.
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
	r.Header.Set("Content-Type", "text/x-component")
	return r
}

// withdrawServer answers the sender, profile and relationship reads, and hands
// every POST to post. The relationship reads after first write when one ran.
type withdrawServer struct {
	before, after, profile string
	post                   func(*http.Request) (*http.Response, error)
	writes                 atomic.Int32
	mu                     sync.Mutex
	requests               []*http.Request
	bodies                 [][]byte
}

func newWithdrawServer(t *testing.T) *withdrawServer {
	return &withdrawServer{
		before:  withdrawFixture(t, "withdraw_relationship_pending.json"),
		after:   withdrawFixture(t, "withdraw_relationship_available.json"),
		profile: withdrawFixture(t, "withdraw_profile.json"),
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
	if s.writes.Load() != 1 {
		t.Fatalf("writes=%d", s.writes.Load())
	}
	req := s.requests[0]
	if req.URL.Host != "www.linkedin.com" || req.URL.Path != "/flagship-web/rsc-action/actions/server-request" ||
		req.URL.Query().Get("sduiid") != "com.linkedin.sdui.requests.mynetwork.addaWithdrawInvitation" {
		t.Fatalf("url=%s", req.URL)
	}
	if req.Header.Get("Csrf-Token") != "fixture" || !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") ||
		req.Header.Get("Idempotency-Key") != "" || req.Header.Get("X-Idempotency-Key") != "" {
		t.Fatalf("headers=%v", req.Header)
	}
	var got, want any
	if err := json.Unmarshal(s.bodies[0], &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(withdrawFixture(t, "withdraw_invitation_request.json")), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("request body differs from the capture:\n%s", s.bodies[0])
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
			if !errors.Is(err, tc.want) || receipt != nil || s.writes.Load() != 0 {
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
			return response(req, 200, strings.TrimPrefix(strings.SplitN(success(t), "\n", 2)[0], "0:")), nil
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
		{name: "no success toast", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, `0:{"response":{"$type":"proto.sdui.responses.ServerRequestResponse","errors":[]}}`), nil
		}, want: ErrWriteUnknown, reason: "withdrawal_receipt"},
		{name: "errors missing", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			return rscResponse(req, 200, strings.Replace(success(t), `"errors":[],`, "", 1)), nil
		}, want: ErrWriteUnknown, reason: "withdrawal_receipt"},
		{name: "two responses", post: func(t *testing.T, req *http.Request) (*http.Response, error) {
			first := strings.SplitN(success(t), "\n", 2)[0]
			return rscResponse(req, 200, first+"\n"+strings.Replace(first, "0:", "1:", 1)), nil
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
			if s.writes.Load() != 1 {
				t.Fatalf("writes=%d err=%v", s.writes.Load(), err)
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
			if got := WriteUnknownReason(err); got != tc.reason {
				t.Fatalf("reason=%q want %q", got, tc.reason)
			}
		})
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
