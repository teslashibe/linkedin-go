package linkedin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
)

// SendConnectionInvitation sends the exact required note. Unknown eligibility
// fails before dispatch, and no invitation without its note is substituted.
func (c *Client) SendConnectionInvitation(ctx context.Context, p InvitationParams) (*InvitationReceipt, error) {
	if err := validateOutreachText(p.Note, InvitationNoteLimit); err != nil {
		return nil, err
	}
	recipient, err := CanonicalMemberURN(p.RecipientURN)
	if err != nil {
		return nil, ErrInvalidParams
	}
	me, err := c.requireSender(ctx, p.ExpectedSenderURN)
	if err != nil {
		return nil, err
	}
	member, err := c.ResolveMember(ctx, p.RecipientProfileURL)
	if err != nil {
		return nil, err
	}
	if err := invitationRecipient(member, recipient, me.URN); err != nil {
		return nil, err
	}
	return c.sendInvitation(ctx, p, recipient, nil)
}

func invitationRecipient(member *Member, recipient, sender string) error {
	if member.URN != recipient {
		return ErrRecipientIdentityMismatch
	}
	switch member.InvitationState {
	case "connected":
		return ErrAlreadyConnected
	case "pending":
		return ErrInvitationPending
	case "available":
	default:
		return ErrEligibilityUnknown
	}
	if recipient == sender {
		return ErrInvalidParams
	}
	return nil
}

func (c *Client) sendInvitation(ctx context.Context, p InvitationParams, recipient string, guard func() error) (*InvitationReceipt, error) {
	payload, _ := json.Marshal(map[string]any{
		"invitee":       map[string]any{"inviteeUnion": map[string]any{"memberProfile": recipient}},
		"customMessage": p.Note,
	})
	body, _, err := c.makeGuardedWriteRequest(ctx, apiBase+"/voyagerRelationshipsDashMemberRelationships?action=verifyQuotaAndCreateV2&decorationId=com.linkedin.voyager.dash.deco.relationships.InvitationCreationResultWithInvitee-2", payload, guard)
	if err != nil {
		return nil, err
	}
	value, err := createdValue(body)
	if err != nil {
		return nil, unknownReceiptReason(writeUnknownCreationValue)
	}
	urn := ""
	for _, key := range []string{"invitationUrn", "*invitation", "entityUrn"} {
		if observed, exists := value[key]; exists {
			candidate, ok := observed.(string)
			if !ok || !receiptURN(candidate, "urn:li:fsd_invitation:") || (urn != "" && urn != candidate) {
				return nil, unknownReceiptReason(writeUnknownInvitationReceipt)
			}
			urn = candidate
		}
	}
	if urn == "" {
		return nil, unknownReceiptReason(writeUnknownInvitationReceipt)
	}
	if !invitationRecipientMatches(value, recipient) {
		return nil, unknownReceiptReason(writeUnknownIdentityMismatch)
	}
	if observed, exists := value["customMessage"]; exists && observed != p.Note {
		return nil, unknownReceiptReason(writeUnknownRequestMismatch)
	}
	return &InvitationReceipt{InvitationURN: urn, RecipientURN: recipient}, nil
}

func invitationRecipientMatches(value map[string]any, recipient string) bool {
	nodes := []map[string]any{value}
	if observed, exists := value["invitee"]; exists {
		invitee, ok := observed.(map[string]any)
		if !ok || hasErrorEnvelope(invitee) {
			return false
		}
		nodes = append(nodes, invitee)
		if observed, exists := invitee["inviteeUnion"]; exists {
			union, ok := observed.(map[string]any)
			if !ok || hasErrorEnvelope(union) {
				return false
			}
			nodes = append(nodes, union)
		}
	}
	for _, node := range nodes {
		for _, key := range []string{"memberProfile", "inviteeUrn", "recipientUrn"} {
			if observed, exists := node[key]; exists {
				raw, ok := observed.(string)
				member, err := CanonicalMemberURN(raw)
				if !ok || err != nil || member != recipient {
					return false
				}
			}
		}
	}
	return true
}

// LinkedIn's sent-invitations page is server-driven UI (SDUI), not Voyager. The
// values are those its own code sent in the smore-agents#803 capture of
// 2026-12-07; Voyager's headers and the earlier body answered HTTP 500.
const (
	withdrawInvitationRequestID = "com.linkedin.sdui.requests.mynetwork.addaWithdrawInvitation"
	withdrawInvitationScreenID  = "com.linkedin.sdui.flagshipnav.mynetwork.invitations.WithdrawConfirmationDialog"
	withdrawInvitationURL       = baseURL + "/flagship-web/rsc-action/actions/server-request?sduiid=" + withdrawInvitationRequestID
	withdrawDialogURL           = baseURL + "/flagship-web/rsc-action/actions/navigation?screenId=" + withdrawInvitationScreenID + "&sduiid=" + withdrawInvitationScreenID
	sentInvitationsURL          = baseURL + "/mynetwork/invitation-manager/sent/"
	sentInvitationsPageKey      = "d_flagship3_people_sent_invitations"
	withdrawDialogPageKey       = "d_flagship3_people_invitations_withdraw_friction"
	sduiApplicationVersion      = "0.2.9088"
	sduiRequestedArguments      = "proto.sdui.actions.requests.RequestedArguments"
	sduiRequestMetadata         = "proto.sdui.common.RequestMetadata"
	sduiServerRequestResponse   = "proto.sdui.responses.ServerRequestResponse"
	sduiShowToast               = "proto.sdui.actions.core.ShowToast"
	sduiToastError              = "ToastPresetCategory_ERROR"
	// The browser also names an opaque per-page layout hash last; it is left out.
	sentInvitationsLayoutTree = `["com.linkedin.sdui.flagshipnav.mynetwork.invitations.InvitationSentWithType#0","com.linkedin.sdui.flagshipnav.mynetwork.invitations.InvitationManagerSent#0","com.linkedin.sdui.flagshipnav.mynetwork.invitations.InvitationManager#0","com.linkedin.sdui.flagshipnav.home.Home#0"]`
)

// WithdrawConnectionInvitation withdraws one pending invitation the session's
// sender sent. Before any write it proves the sender, the invitation URN's form,
// that the named invitation is the member's pending one, and the recipient's
// profile. It then opens the confirmation dialog, as the page does, which only
// renders it, and sends exactly one withdrawal. Neither is ever retried. An
// unproven withdrawal returns ErrWriteUnknown, and the caller must read the
// relationship before any repeat; ErrWithdrawalNotStarted means none was sent.
func (c *Client) WithdrawConnectionInvitation(ctx context.Context, p WithdrawInvitationParams) (*WithdrawInvitationReceipt, error) {
	invitationID, ok := withdrawInvitationID(p.InvitationURN)
	if !ok {
		return nil, ErrInvalidParams
	}
	recipient, err := CanonicalMemberURN(p.RecipientURN)
	if err != nil {
		return nil, ErrInvalidParams
	}
	slug, err := profileSlug(p.RecipientProfileURL)
	if err != nil {
		return nil, ErrInvalidParams
	}
	me, err := c.requireSender(ctx, p.ExpectedSenderURN)
	if err != nil {
		return nil, err
	}
	if recipient == me.URN {
		return nil, ErrInvalidParams
	}
	pending, err := c.pendingInvitation(ctx, recipient, me.URN, p.InvitationURN)
	if err != nil {
		return nil, err
	}
	if pending != p.InvitationURN {
		return nil, ErrInvitationNotPending
	}
	profile, err := c.GetProfile(ctx, slug)
	if err != nil {
		return nil, err
	}
	if observed, err := CanonicalMemberURN(profile.URN); err != nil || observed != recipient || !strings.EqualFold(profile.PublicID, slug) {
		return nil, ErrRecipientIdentityMismatch
	}
	// An answer to either write never repeats a name or id of either member.
	ctx = withAnswerKnown(ctx, []answerPerson{{profile.FirstName, profile.LastName, profile.PublicID}, {me.FirstName, me.LastName, me.PublicID}},
		invitationID, p.InvitationURN, p.RecipientProfileURL, recipient, strings.TrimPrefix(recipient, "urn:li:fsd_profile:"), me.URN, strings.TrimPrefix(me.URN, "urn:li:fsd_profile:"))
	_, _, err = c.makeWriteRequestAs(ctx, withdrawDialogURL, withdrawDialogPayload(invitationID, recipient, profile), nil, func(headers map[string]string) {
		c.applySDUIHeaders(headers, sentInvitationsPageKey, randomBase64(16))
		headers["x-li-layout-tree"] = sentInvitationsLayoutTree
	})
	if err != nil {
		return nil, withdrawalNotStarted(err)
	}
	requestURL := withdrawInvitationURL + "&parentSpanId=" + url.QueryEscape(randomBase64(8))
	body, _, err := c.makeWriteRequestAs(ctx, requestURL, withdrawInvitationPayload(invitationID, recipient, profile), nil, func(headers map[string]string) {
		// The page sends the literal text "undefined" here.
		c.applySDUIHeaders(headers, withdrawDialogPageKey, "undefined")
	})
	if err != nil {
		var dispatched *WriteError
		if !errors.As(err, &dispatched) {
			return nil, withdrawalNotStarted(err)
		}
		return nil, err
	}
	if err := withdrawalOutcome(body); err != nil {
		return nil, err
	}
	return &WithdrawInvitationReceipt{InvitationURN: p.InvitationURN, RecipientURN: recipient}, nil
}

// withdrawInvitationID returns the numeric id LinkedIn's withdraw request is
// keyed by. Only the dash invitation URN form the send receipt records passes.
func withdrawInvitationID(raw string) (string, bool) {
	id, ok := strings.CutPrefix(raw, "urn:li:fsd_invitation:")
	if !ok || id == "" || len(id) > 20 {
		return "", false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return id, true
}

// pendingInvitation reads the member's relationship and returns the pending
// invitation's URN. connected, available and unproven states never return one.
func (c *Client) pendingInvitation(ctx context.Context, recipient, viewer, expected string) (string, error) {
	member := &Member{URN: recipient, InvitationState: "unknown"}
	relationshipID := "urn:li:fsd_memberRelationship:" + strings.TrimPrefix(recipient, "urn:li:fsd_profile:")
	body, err := c.makeRequest(ctx, apiBase+"/voyagerRelationshipsDashMemberRelationships/"+url.PathEscape(relationshipID))
	if errors.Is(err, ErrNotFound) {
		return "", ErrEligibilityUnknown
	}
	if err != nil {
		return "", err
	}
	if err := parseRelationship(body, relationshipID, member, viewer); err != nil {
		return "", err
	}
	switch member.InvitationState {
	case "connected":
		return "", ErrAlreadyConnected
	case "available":
		return "", ErrInvitationNotPending
	case "pending":
	default:
		if member.InvitationEvidence == "invitation_state_missing" {
			ok, err := c.confirmNullSent(ctx, body, relationshipID, recipient, expected)
			if err != nil {
				return "", err
			}
			if ok {
				return expected, nil
			}
		}
		return "", ErrEligibilityUnknown
	}
	// parseRelationship proved this reference is unique and PENDING.
	var root struct {
		Data struct {
			Union struct {
				NoConnection struct {
					InvitationUnion struct {
						Ref string `json:"*invitation"`
					} `json:"invitationUnion"`
				} `json:"noConnection"`
			} `json:"memberRelationshipUnion"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &root) != nil || root.Data.Union.NoConnection.InvitationUnion.Ref == "" {
		return "", ErrEligibilityUnknown
	}
	return root.Data.Union.NoConnection.InvitationUnion.Ref, nil
}

// withdrawalNotStarted reports err as a withdrawal that was never sent. It keeps
// a definite cause, such as a lost session or a rate limit, and the response
// facts, but never ErrWriteUnknown: an unproven dialog withdrew nothing.
func withdrawalNotStarted(err error) error {
	var outcome *WriteError
	if !errors.As(err, &outcome) {
		return errors.Join(ErrWithdrawalNotStarted, err)
	}
	cause := ErrWithdrawalNotStarted
	if !errors.Is(outcome.Cause, ErrWriteUnknown) {
		cause = errors.Join(ErrWithdrawalNotStarted, outcome.Cause)
	}
	notStarted := &WriteError{StatusCode: outcome.StatusCode, RetryAfter: outcome.RetryAfter, Cause: cause, Observation: outcome.Observation, Answer: outcome.Answer}
	if text, ok := WriteAnswerText(err); ok {
		return &answeredWrite{err: notStarted, text: text}
	}
	return notStarted
}

// applySDUIHeaders sets the headers the sent-invitations page sends, and none
// of Voyager's. The session, browser hints and language stay the client's own.
func (c *Client) applySDUIHeaders(headers map[string]string, pageKey, applicationInstance string) {
	bp := c.browser
	tracking := randomBase64(16)
	headers["User-Agent"] = bp.UserAgent
	headers["Accept"] = "*/*"
	if bp.AcceptLanguage != "" {
		headers["Accept-Language"] = bp.AcceptLanguage
	}
	headers["Accept-Encoding"] = "gzip"
	headers["Content-Type"] = "application/json"
	headers["Origin"] = baseURL
	headers["Referer"] = sentInvitationsURL
	headers["csrf-token"] = c.sessionCSRF()
	headers["sec-ch-ua"] = bp.SecChUA
	headers["sec-ch-ua-mobile"] = bp.SecChUAMobile
	headers["sec-ch-ua-platform"] = bp.SecChUAPlatform
	headers["sec-fetch-dest"] = "empty"
	headers["sec-fetch-mode"] = "cors"
	headers["sec-fetch-site"] = "same-origin"
	headers["x-li-rsc-stream"] = "true"
	headers["x-li-sdui-synced-flags"] = `{"messengerNile":false}`
	headers["x-li-anchor-page-key"] = pageKey
	headers["x-li-page-instance"] = "urn:li:page:" + pageKey + ";" + tracking
	headers["x-li-page-instance-tracking-id"] = tracking
	headers["x-li-application-instance"] = applicationInstance
	headers["x-li-application-version"] = sduiApplicationVersion
	headers["x-li-track"] = sduiTrack(bp)
}

// sduiTrack is the page's x-li-track. Unlike Voyager's, it names the SDUI app
// and counts the timezone offset in hours. The timezone and display are sent
// only when the host supplied them, never invented.
func sduiTrack(bp BrowserProfile) string {
	track := map[string]any{"clientVersion": sduiApplicationVersion, "mpVersion": sduiApplicationVersion, "osName": "web", "deviceFormFactor": "DESKTOP", "mpName": "web"}
	if bp.TimezoneName != "" {
		track["timezone"], track["timezoneOffset"] = bp.TimezoneName, float64(bp.TimezoneOffset)/60
	}
	if bp.DisplayDensity > 0 && bp.DisplayWidth > 0 && bp.DisplayHeight > 0 {
		track["displayDensity"], track["displayWidth"], track["displayHeight"] = bp.DisplayDensity, bp.DisplayWidth, bp.DisplayHeight
	}
	value, _ := json.Marshal(track)
	return string(value)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return b
}

func randomBase64(n int) string { return base64.StdEncoding.EncodeToString(randomBytes(n)) }

// randomUUID is a version 4 UUID, as the page names its components and toasts.
func randomUUID() string {
	b := randomBytes(16)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// withdrawDialogPayload opens the page's confirmation dialog for the invitation.
func withdrawDialogPayload(invitationID, recipient string, profile *Profile) []byte {
	payload, _ := json.Marshal(map[string]any{
		"clientArguments": map[string]any{
			"$type":              sduiRequestedArguments,
			"requestedStateKeys": []any{},
			"payload": map[string]any{
				"profileUrn":         strings.TrimPrefix(recipient, "urn:li:fsd_profile:"),
				"queryName":          "ProfileMemberRelationshipRefreshById",
				"trackingActionType": "INVITATION_MANAGER_WITHDRAW",
				"invitationType":     1,
				"inviterActionType":  2,
				"inviteeVanityName":  profile.PublicID,
				"firstName":          profile.FirstName,
				"lastName":           profile.LastName,
				"cardRef":            map[string]any{"key": "auto-component-" + randomUUID()},
				"invitationUrn":      map[string]any{"invitationId": invitationID},
			},
			"requestMetadata":  map[string]any{"$type": sduiRequestMetadata},
			"states":           []any{},
			"screenId":         withdrawInvitationScreenID,
			"knownTemplateIds": []any{},
		},
		"isModal": true,
	})
	return payload
}

// withdrawInvitationPayload is the withdrawal the dialog's button posts.
func withdrawInvitationPayload(invitationID, recipient string, profile *Profile) []byte {
	stateKey := func(namespace, id string) map[string]any {
		return map[string]any{"key": map[string]any{"value": map[string]any{"$case": "id", "id": id}}, "namespace": namespace}
	}
	arguments := map[string]any{
		"$type": sduiRequestedArguments,
		"requestedStateKeys": []any{
			stateKey("", "guidedFlowNumSentInvites"),
			stateKey("guidedFlowUrlAndPictureListNameSpace", "guidedFlowUrlAndPictureList"),
		},
		"payload": map[string]any{
			"inviterActionType":           "InviterActionType_WITHDRAW",
			"inviteeVanityName":           profile.PublicID,
			"firstName":                   profile.FirstName,
			"lastName":                    profile.LastName,
			"profileUrn":                  strings.TrimPrefix(recipient, "urn:li:fsd_profile:"),
			"queryName":                   "ProfileMemberRelationshipRefreshById",
			"firstFiveInviteCount":        map[string]any{"key": "guidedFlowNumSentInvites", "namespace": ""},
			"guidedFlowUrlandProfileList": map[string]any{"key": "guidedFlowUrlAndPictureList", "namespace": "guidedFlowUrlAndPictureListNameSpace"},
			"invitationType":              "GenericInvitationType_CONNECTION",
			"invitationUrn":               map[string]any{"invitationId": invitationID},
		},
		"requestMetadata": map[string]any{"$type": sduiRequestMetadata},
	}
	// The toast the page would show on a failure is part of the request.
	failureText, _ := json.Marshal([]string{"Sorry, unable to withdraw invitation to " + profile.FirstName + ". Please try again."})
	failure := map[string]any{"actions": []any{map[string]any{
		"$type": sduiShowToast,
		"value": map[string]any{
			"duration": "ToastDuration_UNKNOWN",
			"key":      randomUUID(),
			"presetToast": map[string]any{
				"category": sduiToastError,
				"text":     map[string]any{"_payload": map[string]any{"status": "resolved_model", "value": string(failureText), "reason": map[string]any{}}},
			},
		},
	}}}
	// The page's top-level requestedArguments is its own copy of the server
	// request's, with the screen's states, screenId and knownTemplateIds added;
	// the top level itself names none of the three but states. With those
	// three at the top level, as the 12-07 capture was read, LinkedIn answered
	// 500 (smore-agents#1923).
	outer := maps.Clone(arguments)
	outer["states"], outer["screenId"], outer["knownTemplateIds"] = []any{}, withdrawInvitationScreenID, []any{}
	payload, _ := json.Marshal(map[string]any{
		"requestId":          withdrawInvitationRequestID,
		"serverRequest":      map[string]any{"requestId": withdrawInvitationRequestID, "requestedArguments": arguments, "onClientRequestFailureAction": failure},
		"states":             []any{},
		"requestedArguments": outer,
	})
	return payload
}

// withdrawalOutcome reads the RSC stream's one ServerRequestResponse. An empty
// errors list is a withdrawal; listed errors, or an error toast among the
// answer's own actions, are a refusal; anything else is unknown.
func withdrawalOutcome(body []byte) error {
	return serverRequestOutcome(body, writeUnknownWithdrawalReceipt)
}

func serverRequestOutcome(body []byte, reason string) error {
	var responses []map[string]any
	for _, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if i := bytes.IndexByte(line, ':'); i > 0 && rscRowID(line[:i]) {
			line = line[i+1:]
		}
		var row map[string]any
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		if response, ok := row["response"].(map[string]any); ok && response["$type"] == sduiServerRequestResponse {
			responses = append(responses, response)
		}
	}
	if len(responses) != 1 {
		return unknownReceiptReason(reason)
	}
	response := responses[0]
	listed, isList := response["errors"].([]any)
	if (isList && len(listed) > 0) || showsErrorToast(response["completionAction"]) {
		return &WriteError{StatusCode: http.StatusOK, Cause: ErrWriteRejected}
	}
	if !isList {
		return unknownReceiptReason(reason)
	}
	return nil
}

func rscRowID(id []byte) bool {
	if len(id) > 8 {
		return false
	}
	for _, b := range id {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

// showsErrorToast reads only the answer's own actions. A success also replaces a
// whole page component, whose buttons carry error toasts for their own failures.
func showsErrorToast(completion any) bool {
	action, _ := completion.(map[string]any)
	actions, _ := action["actions"].([]any)
	for _, raw := range actions {
		step, _ := raw.(map[string]any)
		value, _ := step["value"].(map[string]any)
		toast, _ := value["presetToast"].(map[string]any)
		if step["$type"] == sduiShowToast && toast["category"] == sduiToastError {
			return true
		}
	}
	return false
}
