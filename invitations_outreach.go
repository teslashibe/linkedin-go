package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

const (
	withdrawInvitationRequestID = "com.linkedin.sdui.requests.mynetwork.addaWithdrawInvitation"
	withdrawInvitationScreenID  = "com.linkedin.sdui.flagshipnav.mynetwork.invitations.WithdrawConfirmationDialog"
	withdrawInvitationURL       = baseURL + "/flagship-web/rsc-action/actions/server-request?sduiid=" + withdrawInvitationRequestID
	sduiServerRequestResponse   = "proto.sdui.responses.ServerRequestResponse"
	sduiToastSuccess            = "ToastPresetCategory_SUCCESS"
	sduiToastError              = "ToastPresetCategory_ERROR"
)

// WithdrawConnectionInvitation withdraws one pending invitation the session's
// sender sent. Before any write it proves the sender, the invitation URN's form,
// that the named invitation is the member's pending one, and the recipient's
// profile. It then sends exactly one POST and never retries: an unproven
// outcome returns ErrWriteUnknown, and the caller must read the relationship
// before any repeat.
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
	pending, err := c.pendingInvitation(ctx, recipient, me.URN)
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
	payload := withdrawInvitationPayload(invitationID, recipient, profile)
	body, _, err := c.makeGuardedWriteRequest(ctx, withdrawInvitationURL, payload, nil)
	if err != nil {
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
func (c *Client) pendingInvitation(ctx context.Context, recipient, viewer string) (string, error) {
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

// withdrawInvitationPayload is the body LinkedIn's sent-invitations page posts
// to its server-request action, as captured in smore-agents#799.
func withdrawInvitationPayload(invitationID, recipient string, profile *Profile) []byte {
	stateKey := func(namespace, id string) map[string]any {
		return map[string]any{
			"$type": "proto.sdui.StateKey", "value": "", "namespace": namespace, "isEncrypted": false,
			"key": map[string]any{"$type": "proto.sdui.Key", "value": map[string]any{"$case": "id", "id": id}},
		}
	}
	arguments := map[string]any{
		"$type": "proto.sdui.actions.requests.RequestedArguments",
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
		"requestMetadata": map[string]any{"$type": "proto.sdui.common.RequestMetadata"},
	}
	payload, _ := json.Marshal(map[string]any{
		"requestId":          withdrawInvitationRequestID,
		"serverRequest":      map[string]any{"requestId": withdrawInvitationRequestID, "requestedArguments": arguments},
		"requestedArguments": arguments,
		"states":             []any{},
		"screenId":           withdrawInvitationScreenID,
		"knownTemplateIds":   []any{},
		"isApfcEnabled":      false,
		"isStreaming":        false,
		"rumPageKey":         "",
	})
	return payload
}

// withdrawalOutcome reads the RSC stream's one ServerRequestResponse. An empty
// errors list with a success toast is a withdrawal; listed errors or an error
// toast are a refusal; anything else is unknown.
func withdrawalOutcome(body []byte) error {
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
		return unknownReceiptReason(writeUnknownWithdrawalReceipt)
	}
	response := responses[0]
	listed, isList := response["errors"].([]any)
	toasts := map[string]bool{}
	collectToastCategories(response["completionAction"], toasts)
	if (isList && len(listed) > 0) || toasts[sduiToastError] {
		return &WriteError{StatusCode: http.StatusOK, Cause: ErrWriteRejected}
	}
	if !isList || !toasts[sduiToastSuccess] {
		return unknownReceiptReason(writeUnknownWithdrawalReceipt)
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

func collectToastCategories(value any, into map[string]bool) {
	switch node := value.(type) {
	case map[string]any:
		if toast, ok := node["presetToast"].(map[string]any); ok {
			if category, ok := toast["category"].(string); ok {
				into[category] = true
			}
		}
		for _, child := range node {
			collectToastCategories(child, into)
		}
	case []any:
		for _, child := range node {
			collectToastCategories(child, into)
		}
	}
}
