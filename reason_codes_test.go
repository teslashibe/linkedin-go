package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Provider text that a redaction must never let through: an email, a name, a
// profile id, a URL and an invitation id, planted in every field it could ride.
const planted = "jane.doe@example.com Jane Doe ACoAAplanted https://www.linkedin.com/in/jane-doe 7000000000000000009"

func leaks(t *testing.T, what string, value any) {
	t.Helper()
	raw, _ := json.Marshal(value)
	for _, bit := range strings.Fields(planted) {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(bit)) {
			t.Fatalf("%s leaks %q: %s", what, bit, raw)
		}
	}
}

var evidenceEnum = regexp.MustCompile(`^(no_relationship_data|no_relationship_union|no_verified_sender|connection_not_included|connection_member_unknown|no_connection_union|invitation_not_included|invitation_state_(missing|accepted|ignored|withdrawn|deleted|expired|declined|sent|other)|no_invitation_unbound|no_invitation_union|no_invitation_proof|legacy_networkinfo)$`)

// Each way the relationship read can prove nothing names a fixed reason, and a
// state LinkedIn invents, even one holding an email or a name, reads as other.
func TestRelationshipEvidenceIsAnEnum(t *testing.T) {
	const prefix = `{"data":{"entityUrn":"urn:li:fsd_memberRelationship:RECIPIENT","memberRelationshipUnion":`
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	for _, tc := range []struct{ body, viewer, want string }{
		{`{"data":null}`, "SELF", "no_relationship_data"},
		{`{"data":{"entityUrn":"urn:li:fsd_memberRelationship:RECIPIENT"}}`, "SELF", "no_relationship_union"},
		{prefix + `{}}}`, "SELF", "no_connection_union"},
		{prefix + `{"*connection":"urn:li:fsd_connection:CONNECTION"}}}`, "SELF", "connection_not_included"},
		{prefix + `{"*connection":"urn:li:fsd_connection:(SELF,RECIPIENT)"}}}`, "", "no_verified_sender"},
		{prefix + `{"*connection":"urn:li:fsd_connection:CONNECTION"}},"included":[{"entityUrn":"urn:li:fsd_connection:CONNECTION"}]}`, "SELF", "connection_member_unknown"},
		{prefix + `{"noConnection":{"invitationUnion":{"*invitation":"urn:li:fsd_invitation:1"}}}}}`, "SELF", "invitation_not_included"},
		{prefix + `{"noConnection":{"invitationUnion":{"*invitation":"urn:li:fsd_invitation:1"}}}},"included":[{"entityUrn":"urn:li:fsd_invitation:1"}]}`, "SELF", "invitation_state_missing"},
		{prefix + `{"noConnection":{"invitationUnion":{"*invitation":"urn:li:fsd_invitation:1"}}}},"included":[{"entityUrn":"urn:li:fsd_invitation:1","invitationState":"ACCEPTED"}]}`, "SELF", "invitation_state_accepted"},
		{prefix + `{"noConnection":{"invitationUnion":{"*invitation":"urn:li:fsd_invitation:1"}}}},"included":[{"entityUrn":"urn:li:fsd_invitation:1","invitationState":` + q(planted) + `}]}`, "SELF", "invitation_state_other"},
		{prefix + `{"noConnection":{"memberDistance":"DISTANCE_2"}}}}`, "SELF", "no_invitation_union"},
		{prefix + `{"noConnection":{"invitationUnion":{"noInvitation":null}}}}}`, "SELF", "no_invitation_proof"},
		{`{"data":{"memberRelationshipUnion":{"noConnection":{"invitationUnion":{"noInvitation":{}}}}}}`, "SELF", "no_invitation_unbound"},
	} {
		viewer := ""
		if tc.viewer != "" {
			viewer = "urn:li:fsd_profile:" + tc.viewer
		}
		member := &Member{URN: "urn:li:fsd_profile:RECIPIENT", InvitationState: "unknown"}
		if err := parseRelationship([]byte(tc.body), "urn:li:fsd_memberRelationship:RECIPIENT", member, viewer); err != nil {
			t.Fatalf("%s: %v", tc.want, err)
		}
		if member.InvitationState != "unknown" || member.InvitationEvidence != tc.want || !evidenceEnum.MatchString(member.InvitationEvidence) {
			t.Errorf("want %s: %+v", tc.want, member)
		}
		leaks(t, tc.want, member.InvitationEvidence)
	}
	// Known states carry no evidence.
	for _, body := range []string{
		prefix + `{"noConnection":{"invitationUnion":{"noInvitation":{}}}}}}`,
		prefix + `{"noConnection":{"invitationUnion":{"*invitation":"urn:li:fsd_invitation:1"}}}},"included":[{"entityUrn":"urn:li:fsd_invitation:1","invitationState":"PENDING"}]}`,
	} {
		member := &Member{URN: "urn:li:fsd_profile:RECIPIENT", InvitationState: "unknown"}
		if err := parseRelationship([]byte(body), "urn:li:fsd_memberRelationship:RECIPIENT", member, "urn:li:fsd_profile:SELF"); err != nil || member.InvitationState == "unknown" || member.InvitationEvidence != "" {
			t.Errorf("known state %+v %v", member, err)
		}
	}
}

// A failed write keeps only its answer's shape. Provider text with an email,
// a name, ids and a URL never reaches the error, its message or its shape.
func TestFailedWriteKeepsOnlyTheShape(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       WriteBodyShape
	}{
		{"rsc stream", "1:[]\n2:E{\"digest\":\"" + planted + "\",\"message\":\"" + planted + "\"}\n0:{\"response\":{\"$type\":\"proto.sdui.responses.ServerRequestResponse\",\"errors\":[{\"message\":\"" + planted + "\"},{}]}}\n", 500,
			WriteBodyShape{Format: "rsc", RSCRows: 3, RSCErrorRows: 1, SDUIResponses: 1, SDUIErrors: 2}},
		{"json", `{"status":500,"message":"` + planted + `"}`, 500, WriteBodyShape{Format: "json"}},
		{"json refusal", `{"status":403,"code":"` + planted + `","message":"` + planted + `"}`, 403, WriteBodyShape{Format: "json"}},
		{"html", `<html><body>` + planted + `</body></html>`, 502, WriteBodyShape{Format: "html"}},
		{"text", planted, 500, WriteBodyShape{Format: "other"}},
		{"empty", "", 503, WriteBodyShape{Format: "empty"}},
		{"too large", strings.Repeat("x", rejectionBodyLimit+10), 500, WriteBodyShape{Format: "other", Truncated: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := offlineClient(func(req *http.Request) (*http.Response, error) {
				r := response(req, tc.status, tc.body)
				r.Header.Set("Content-Type", "application/octet-stream")
				return r, nil
			})
			_, _, err := c.makeWriteRequestAs(context.Background(), withdrawInvitationURL, []byte(`{}`), nil, func(h map[string]string) { c.applySDUIHeaders(h, withdrawDialogPageKey, "undefined") })
			shape, ok := WriteBodyShapeOf(err)
			if !ok {
				t.Fatalf("no shape: %v", err)
			}
			tc.want.Bytes = min(len(tc.body), rejectionBodyLimit+1)
			if shape != tc.want {
				t.Fatalf("shape=%+v want %+v", shape, tc.want)
			}
			leaks(t, "shape", shape)
			leaks(t, "error", err.Error())
			var outcome *WriteError
			if errors.As(err, &outcome) {
				leaks(t, "observation", outcome.Observation.Sanitized())
			}
		})
	}
	// A failed dialog keeps its shape through ErrWithdrawalNotStarted.
	s := newWithdrawServer(t)
	s.dialog = func(req *http.Request) (*http.Response, error) { return response(req, 500, `{"m":"`+planted+`"}`), nil }
	_, err := s.client().WithdrawConnectionInvitation(context.Background(), withdrawParams())
	if shape, ok := WriteBodyShapeOf(err); !errors.Is(err, ErrWithdrawalNotStarted) || !ok || shape.Format != "json" {
		t.Fatalf("dialog shape=%+v ok=%t err=%v", shape, ok, err)
	}
	// A write that succeeded carries none.
	if _, ok := WriteBodyShapeOf(nil); ok {
		t.Fatal("shape without an error")
	}
}
