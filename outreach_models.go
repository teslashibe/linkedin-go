package linkedin

import (
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf16"
)

// These conservative application limits are not claims about LinkedIn's maximums.
// InvitationNoteLimit is the note length LinkedIn allows paid accounts (Premium,
// Sales Navigator, Recruiter); free accounts get BasicInvitationNoteLimit. The SDK
// cannot tell a sender's plan, so callers that cannot either should hold notes to
// BasicInvitationNoteLimit.
const (
	MessageLimit             = 1000
	CommentLimit             = 1000
	InvitationNoteLimit      = 300
	BasicInvitationNoteLimit = 200
)

// UTF16Length counts browser-style text units without changing the text.
func UTF16Length(text string) int { return len(utf16.Encode([]rune(text))) }

// Member is a resolved profile and the authenticated sender's observed relationship.
// Zero/unknown values never establish sending eligibility.
type Member struct {
	URN              string `json:"urn"`
	PublicID         string `json:"publicId"`
	ProfileURL       string `json:"profileUrl"`
	ConnectionDegree int    `json:"connectionDegree"`
	InvitationState  string `json:"invitationState"`
	// InvitationEvidence says, as a fixed reason, why InvitationState is
	// "unknown"; empty otherwise. Never provider text, a name or an id.
	InvitationEvidence string `json:"invitationEvidence,omitempty"`
}

// WriteBodyShape describes a failed write's answer by its shape only: format,
// size and counts, never provider text, names, ids or URLs.
type WriteBodyShape struct {
	// Format is empty, html, json, rsc (a server components stream) or other.
	Format    string `json:"format"`
	Bytes     int    `json:"bytes"`
	Truncated bool   `json:"truncated,omitempty"`
	// RSCRows and RSCErrorRows count a stream's rows and its error rows.
	RSCRows      int `json:"rsc_rows,omitempty"`
	RSCErrorRows int `json:"rsc_error_rows,omitempty"`
	// SDUIResponses and SDUIErrors count server-request answers and the
	// entries of their errors lists.
	SDUIResponses int `json:"sdui_responses,omitempty"`
	SDUIErrors    int `json:"sdui_errors,omitempty"`
}

// WriteBodyShapeOf returns the shape of a failed write's answer, when the
// write got one.
func WriteBodyShapeOf(err error) (WriteBodyShape, bool) {
	var outcome *WriteError
	if errors.As(err, &outcome) && outcome.Answer != nil {
		return *outcome.Answer, true
	}
	return WriteBodyShape{}, false
}

type CommentTarget struct {
	PostURN          string `json:"postUrn"`
	ActivityURN      string `json:"activityUrn"`
	ParentCommentURN string `json:"parentCommentUrn,omitempty"`
}

type DirectMessageParams struct {
	RecipientURN        string
	RecipientProfileURL string
	ExpectedSenderURN   string
	Body                string
	// Files are optional, up to MessageFileLimit. Each is uploaded before the
	// message is sent; if any upload fails, no message is sent.
	Files []MessageFile
}

type MessageReceipt struct {
	MessageURN      string `json:"messageUrn"`
	ConversationURN string `json:"conversationUrn"`
}

type CreateCommentParams struct {
	PostURN           string
	ActivityURN       string
	ExpectedSenderURN string
	ParentCommentURN  string
	Text              string
}

type InvitationParams struct {
	RecipientURN        string
	RecipientProfileURL string
	ExpectedSenderURN   string
	Note                string
}

type InvitationReceipt struct {
	InvitationURN string `json:"invitationUrn"`
	RecipientURN  string `json:"recipientUrn"`
}

// WithdrawInvitationParams names one pending invitation the sender sent.
// RecipientProfileURL supplies the vanity name and display name LinkedIn's
// withdraw request carries; the profile it resolves must be RecipientURN.
type WithdrawInvitationParams struct {
	ExpectedSenderURN   string
	RecipientURN        string
	RecipientProfileURL string
	InvitationURN       string
}

// WithdrawInvitationReceipt records a withdrawal LinkedIn confirmed. Callers
// should still read the member's relationship back before treating the
// invitation as gone.
type WithdrawInvitationReceipt struct {
	InvitationURN string `json:"invitationUrn"`
	RecipientURN  string `json:"recipientUrn"`
}

var (
	ErrIdentityUnavailable       = errors.New("linkedin: authenticated identity unavailable")
	ErrSenderIdentityMismatch    = errors.New("linkedin: authenticated sender identity changed")
	ErrRecipientIdentityMismatch = errors.New("linkedin: resolved recipient identity changed")
	ErrRecipientNotMessageable   = errors.New("linkedin: recipient is not an eligible first-degree connection")
	ErrAlreadyConnected          = errors.New("linkedin: recipient is already connected")
	ErrInvitationPending         = errors.New("linkedin: invitation is already pending")
	ErrEmailRequired             = errors.New("linkedin: recipient email is required")
	ErrNoteUnavailable           = errors.New("linkedin: personalized invitation note is unavailable")
	// ErrInvitationNotPending means the named invitation is not the member's
	// pending invitation: there is none, or a different one is pending.
	ErrInvitationNotPending = errors.New("linkedin: invitation is not pending")
	// ErrWithdrawalNotStarted means the withdrawal request itself was never
	// sent: opening its confirmation dialog failed, or a check between the two
	// did. Nothing was withdrawn. It never accompanies ErrWriteUnknown.
	ErrWithdrawalNotStarted = errors.New("linkedin: invitation withdrawal was not sent")
	// ErrCannotResendYet is recipient-scoped: LinkedIn refuses a new invitation
	// to this member for now, typically after a recently withdrawn invitation.
	ErrCannotResendYet = errors.New("linkedin: recipient cannot be invited again yet")
	// ErrInvitationLimit is account-scoped: the sender reached an invitation cap.
	ErrInvitationLimit    = errors.New("linkedin: sender reached an invitation limit")
	ErrEligibilityUnknown = errors.New("linkedin: recipient eligibility unavailable")
	ErrWriteUnknown       = errors.New("linkedin: provider write outcome is unknown; do not repeat")
	ErrWriteRejected      = errors.New("linkedin: provider rejected write")
)

// WriteError contains safe provider outcome metadata, never a response body.
// Once dispatch starts, an unproven failure unwraps to ErrWriteUnknown.
type WriteError struct {
	StatusCode    int
	RetryAfter    time.Duration
	Cause         error
	Observation   ResponseObservation
	unknownReason string
	unknownDetail string
	// Answer is the shape of a failed write's answer, when it got one.
	Answer *WriteBodyShape
}

func (e *WriteError) Error() string { return fmt.Sprintf("%v (HTTP %d)", e.Cause, e.StatusCode) }
func (e *WriteError) Unwrap() error { return e.Cause }

const (
	writeUnknownTransport           = "transport"
	writeUnknownResponseBody        = "response_body"
	writeUnknownResponseContent     = "response_content"
	writeUnknownResponseStatus      = "response_status"
	writeUnknownCreationValue       = "creation_value"
	writeUnknownMessageReceipt      = "message_receipt"
	writeUnknownConversationReceipt = "conversation_receipt"
	writeUnknownCommentReceipt      = "comment_receipt"
	writeUnknownCommentHeader       = "comment_header"
	writeUnknownInvitationReceipt   = "invitation_receipt"
	writeUnknownFeedReceipt         = "feed_receipt"
	writeUnknownWithdrawalReceipt   = "withdrawal_receipt"
	writeUnknownIdentityMismatch    = "identity_mismatch"
	writeUnknownRequestMismatch     = "request_mismatch"
	writeUnknownAttachmentReceipt   = "attachment_receipt"
	commentReceiptIDType            = "id_type"
	commentReceiptIDInvalid         = "id_invalid"
	commentReceiptPostMismatch      = "post_mismatch"
	commentReceiptExistingParent    = "existing_parent"
	commentReceiptAliasMismatch     = "alias_mismatch"
	commentReceiptIDMissing         = "id_missing"
	commentReceiptDetailUnsupported = "detail_unsupported"
	identityMismatchMailbox         = "mailbox"
	identityMismatchSender          = "sender"
	identityMismatchSenderRef       = "sender_ref"
	identityMismatchActor           = "actor"
	identityMismatchRecipient       = "recipient"
	identityMismatchHostRecipients  = "host_recipients"
)

// WriteUnknownReason returns a bounded diagnostic code for an uncertain write,
// or an empty string for a definite outcome. It never returns provider content.
func WriteUnknownReason(err error) string {
	if !errors.Is(err, ErrWriteUnknown) {
		return ""
	}
	var outcome *WriteError
	if errors.As(err, &outcome) {
		switch outcome.unknownReason {
		case writeUnknownTransport, writeUnknownResponseBody, writeUnknownResponseContent,
			writeUnknownResponseStatus, writeUnknownCreationValue, writeUnknownMessageReceipt,
			writeUnknownConversationReceipt, writeUnknownCommentReceipt, writeUnknownCommentHeader,
			writeUnknownInvitationReceipt, writeUnknownWithdrawalReceipt, writeUnknownFeedReceipt, writeUnknownIdentityMismatch,
			writeUnknownRequestMismatch, writeUnknownAttachmentReceipt:
			return outcome.unknownReason
		}
	}
	return "unclassified"
}

// WriteUnknownDetail refines the comment_receipt and identity_mismatch reasons
// with a fixed enum. It never exposes provider content and does not change the
// uncertain outcome.
func WriteUnknownDetail(err error) string {
	var details []string
	switch WriteUnknownReason(err) {
	case writeUnknownCommentReceipt:
		details = []string{commentReceiptIDType, commentReceiptIDInvalid, commentReceiptPostMismatch,
			commentReceiptExistingParent, commentReceiptAliasMismatch, commentReceiptIDMissing,
			commentReceiptDetailUnsupported}
	case writeUnknownIdentityMismatch:
		// Comment and invitation identity checks carry no field detail.
		details = []string{"", identityMismatchMailbox, identityMismatchSender, identityMismatchSenderRef,
			identityMismatchActor, identityMismatchRecipient, identityMismatchHostRecipients}
	default:
		return ""
	}
	var outcome *WriteError
	if errors.As(err, &outcome) && slices.Contains(details, outcome.unknownDetail) {
		return outcome.unknownDetail
	}
	return "unclassified"
}
