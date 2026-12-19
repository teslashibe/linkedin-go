package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

const sentFixtureID = "7000000000000000001"

func sentFixtureAction(id, member string) string {
	return `{"$type":"proto.sdui.actions.core.Navigate","value":{"content":{"$case":"screen","screen":{"screenId":"` + withdrawInvitationScreenID + `","requestedArguments":{"$type":"` + sduiRequestedArguments + `","payload":{"profileUrn":"` + member + `","invitationUrn":{"invitationId":"` + id + `"},"invitationType":1,"inviterActionType":2,"trackingActionType":"INVITATION_MANAGER_WITHDRAW"}}}}}}`
}

func sentFixturePage(actions ...string) string {
	return "1:[{\"children\":[" + strings.Join(actions, ",") + "]}]\n0:{}\n"
}

func nullSentClient(t *testing.T, s *withdrawServer, page func(start int) (string, int)) *Client {
	t.Helper()
	s.before = strings.Replace(s.before, `"PENDING"`, `null`, 1)
	c := s.client()
	base := c.httpClient.Transport
	c.httpClient.Transport = outreachTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/flagship-web/rsc-action/actions/pagination" {
			return base.RoundTrip(r)
		}
		if r.Method != "POST" || r.URL.Query().Get("sduiid") != sentPager || r.Header.Get("Referer") != sentInvitationsURL || r.GetBody != nil {
			t.Fatal("invalid pager request")
		}
		var args struct {
			Client struct{ Payload json.RawMessage } `json:"clientArguments"`
			Pager  struct {
				Args struct{ Payload json.RawMessage } `json:"requestedArguments"`
			} `json:"paginationRequest"`
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(b, &args) != nil || !bytes.Equal(args.Client.Payload, args.Pager.Args.Payload) {
			t.Fatal("pager argument mismatch")
		}
		var filter struct {
			InvitationStartIndex    *int
			InvitationDirectionEnum string
			InvitationTypeEnum      []string
		}
		if json.Unmarshal(args.Client.Payload, &filter) != nil || filter.InvitationStartIndex == nil || filter.InvitationDirectionEnum != "PendingInvitationDirection_SENT" || len(filter.InvitationTypeEnum) != 1 || filter.InvitationTypeEnum[0] != "GenericInvitationType_CONNECTION" {
			t.Fatal("invalid pager filter")
		}
		body, status := page(*filter.InvitationStartIndex)
		return rscResponse(r, status, body), nil
	})
	if _, err := c.GetMe(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNullSentExactAction(t *testing.T) {
	for _, changed := range []bool{false, true} {
		s := newWithdrawServer(t)
		n, reads := 0, 0
		c := nullSentClient(t, s, func(start int) (string, int) {
			n++
			if start == 720 {
				reads++
				if changed && reads > 1 {
					return sentFixturePage(sentFixtureAction(sentFixtureID, "OTHER")), 200
				}
				return sentFixturePage(sentFixtureAction(sentFixtureID, "RECIPIENT")), 200
			}
			if start > 720 {
				return sentFixturePage(), 200
			}
			var rows []string
			for i := 0; i < 10; i++ {
				rows = append(rows, sentFixtureAction(strconv.FormatInt(7000000000000001000-int64(start+i), 10), "OTHER"))
			}
			return sentFixturePage(rows...), 200
		})
		ctx := context.Background()
		p := withdrawParams()
		m, err := c.GetMemberRelationship(ctx, p.RecipientURN)
		if err != nil || m.InvitationState != "unknown" || n != 0 {
			t.Fatal("general relationship must remain unknown")
		}
		m, done, err := c.ReadInvitationWithdrawal(ctx, p.RecipientURN, p.InvitationURN)
		if err != nil || m.InvitationState != "pending" || m.InvitationEvidence != "" || done || n > 10 {
			t.Fatalf("member=%+v done=%v reads=%d err=%v", m, done, n, err)
		}
		before := n
		receipt, err := c.WithdrawConnectionInvitation(ctx, p)
		if n != before+1 || reads != 2 {
			t.Fatalf("missing fresh page check, reads=%d total=%d", reads, n)
		}
		if changed {
			if receipt != nil || !errors.Is(err, ErrEligibilityUnknown) || s.dialogs.Load() != 0 || s.writes.Load() != 0 {
				t.Fatal("stale eligibility reused")
			}
		} else if receipt == nil || err != nil || s.dialogs.Load() != 1 || s.writes.Load() != 1 {
			t.Fatalf("expected one withdrawal: %v", err)
		}
	}
}

func TestNullSentRefusesWithoutProof(t *testing.T) {
	exact := sentFixtureAction(sentFixtureID, "RECIPIENT")
	for name, tc := range map[string]struct {
		page   string
		status int
	}{
		"empty":           {sentFixturePage(), 200},
		"other recipient": {sentFixturePage(sentFixtureAction(sentFixtureID, "OTHER")), 200},
		"other id":        {sentFixturePage(sentFixtureAction("7000000000000000002", "RECIPIENT")), 200},
		"duplicate":       {sentFixturePage(exact, exact), 200},
		"other dialog":    {sentFixturePage(strings.Replace(exact, withdrawInvitationScreenID, "Other", 1)), 200},
		"other action":    {sentFixturePage(strings.Replace(exact, "INVITATION_MANAGER_WITHDRAW", "OTHER", 1)), 200},
		"text":            {sentFixturePage(strconv.Quote(exact)), 200},
		"stream error":    {sentFixturePage(exact) + "2:E{}\n", 200},
		"pager failure":   {"oops", 500},
	} {
		t.Run(name, func(t *testing.T) {
			s := newWithdrawServer(t)
			pages := 0
			c := nullSentClient(t, s, func(int) (string, int) { pages++; return tc.page, tc.status })
			receipt, err := c.WithdrawConnectionInvitation(context.Background(), withdrawParams())
			if !errors.Is(err, ErrEligibilityUnknown) || IsWriteUnknown(err) || receipt != nil || s.writes.Load() != 0 || s.dialogs.Load() != 0 || pages != 1 {
				t.Fatalf("err=%v pages=%d", err, pages)
			}
		})
	}
}

func TestNullSentRequiresExactRelationship(t *testing.T) {
	for name, edit := range map[string][2]string{
		"omitted":  {`"invitationState":null,`, ""},
		"empty":    {"null", `""`},
		"received": {"SENT", "RECEIVED"},
		"ignored":  {"null", `"IGNORED"`},
		"other id": {sentFixtureID, "7000000000000000002"},
		"unbound":  {`"entityUrn":"urn:li:fsd_memberRelationship:RECIPIENT",`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newWithdrawServer(t)
			c := nullSentClient(t, s, func(int) (string, int) { t.Fatal("unexpected pager read"); return "", 500 })
			s.before = strings.ReplaceAll(s.before, edit[0], edit[1])
			if _, err := c.WithdrawConnectionInvitation(context.Background(), withdrawParams()); err == nil || s.writes.Load() != 0 || s.dialogs.Load() != 0 {
				t.Fatal("unexpected write")
			}
		})
	}
}
