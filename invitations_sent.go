package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"strconv"
)

// The Sent tab uses a read-only SDUI pager. Keep the query limited to
// outgoing connection invitations, without suggestions or bulk actions.
const sentPager = "com.linkedin.sdui.pagers.mynetwork.scribeSentInvitationManagerList"

func sentPagePayload(start int) []byte {
	args := map[string]any{
		"$type": sduiRequestedArguments, "requestedStateKeys": []any{},
		"requestMetadata": map[string]any{"$type": sduiRequestMetadata},
		"payload": map[string]any{
			"invitationDirectionEnum":       "PendingInvitationDirection_SENT",
			"invitationTypeEnum":            []string{"GenericInvitationType_CONNECTION"},
			"invitationClassificationTypes": []any{}, "relevantLevels": []any{},
			"filterCriteriaEnum": "FilterCriteria_UNKNOWN", "highlightedInvitationIds": []any{},
			"showCleanupBulkFooter": false, "inlineBulkCategory": "Focused",
			"suggestionsEnabled": false, "paginateSuggestions": false,
			"invitationPaginationCacheHoldout": false, "phase": "Invitations", "invitationStartIndex": start,
		},
	}
	client := maps.Clone(args)
	client["states"], client["knownTemplateIds"] = []any{}, []any{}
	client["screenId"] = "com.linkedin.sdui.flagshipnav.mynetwork.invitations.InvitationSentWithType"
	body, _ := json.Marshal(map[string]any{
		"pagerId":         sentPager,
		"clientArguments": client,
		"paginationRequest": map[string]any{
			"$type": "proto.sdui.actions.requests.PaginationRequest", "pagerId": sentPager,
			"trigger": map[string]any{"$case": "itemDistanceTrigger", "itemDistanceTrigger": map[string]any{
				"$type": "proto.sdui.actions.requests.ItemDistanceTrigger", "preloadDistance": 3, "preloadLength": 250}},
			"retryCount": 2, "requestedArguments": args,
		},
	})
	return body
}

// A page number only saves a second search during the same withdrawal. Never
// cache eligibility. Both the initial read and the final check fetch the page.
// Invitation IDs usually descend by send time. Ordering is only a search hint:
// absence, a moved row or an unexpected page can never establish eligibility.
func (c *Client) sentInvitationPending(ctx context.Context, recipient, urn string) (bool, error) {
	id, valid := withdrawInvitationID(urn)
	if !valid {
		return false, nil
	}
	want, err := strconv.ParseUint(id, 10, 64)
	if err != nil || want == 0 {
		return false, nil
	}
	const pageSize = 10
	lo, hi := 0, 255
	page := int(c.sentPageHint.Load())
	for attempts := 0; lo <= hi && attempts < 10; attempts++ {
		endpoint := baseURL + "/flagship-web/rsc-action/actions/pagination?sduiid=" + sentPager + "&parentSpanId=" + url.QueryEscape(randomBase64(8))
		raw, _, err := c.makeWriteRequestAs(ctx, endpoint, sentPagePayload(page*pageSize), nil, func(h map[string]string) {
			c.applySDUIHeaders(h, sentInvitationsPageKey, randomBase64(16))
		})
		if err != nil {
			// This POST only loads a list. Never expose it as an uncertain write.
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			var w *WriteError
			if errors.As(err, &w) {
				if errors.Is(err, ErrWriteUnknown) || errors.Is(err, ErrWriteRejected) {
					return false, ErrEligibilityUnknown
				}
				return false, w.Cause
			}
			return false, err
		}
		rows, ok := sentActions(raw)
		if !ok {
			return false, nil
		}
		if len(rows) == 0 {
			hi = page - 1
		} else {
			var first, last uint64
			found := false
			for i, row := range rows {
				n, err := strconv.ParseUint(row.id, 10, 64)
				if err != nil || n == 0 || i > 0 && n >= last {
					return false, nil
				}
				if i == 0 {
					first = n
				}
				last = n
				if row.id == id || row.member == recipient {
					if found || row.id != id || row.member != recipient {
						return false, nil
					}
					found = true
				}
			}
			if found {
				c.sentPageHint.Store(int32(page))
				return true, nil
			}
			switch {
			case want > first:
				hi = page - 1
			case want < last && len(rows) == pageSize:
				lo = page + 1
			default:
				return false, nil
			}
		}
		page = (lo + hi) / 2
	}
	return false, nil
}

type sentAction struct{ id, member string }

// Only a native navigation action to the confirmation screen counts. Text,
// suggestions and a bare occurrence of an invitation ID prove nothing.
func sentActions(raw []byte) ([]sentAction, bool) {
	var rows []sentAction
	var visit func(any, int) bool
	visit = func(v any, depth int) bool {
		if depth > 80 {
			return false
		}
		switch x := v.(type) {
		case []any:
			for _, child := range x {
				if !visit(child, depth+1) {
					return false
				}
			}
		case map[string]any:
			if x["$type"] == "proto.sdui.actions.core.Navigate" {
				value, _ := x["value"].(map[string]any)
				content, _ := value["content"].(map[string]any)
				screen, _ := content["screen"].(map[string]any)
				if screen["screenId"] == withdrawInvitationScreenID {
					args, _ := screen["requestedArguments"].(map[string]any)
					p, _ := args["payload"].(map[string]any)
					ref, _ := p["invitationUrn"].(map[string]any)
					id, _ := ref["invitationId"].(string)
					member, _ := p["profileUrn"].(string)
					if content["$case"] != "screen" || args["$type"] != sduiRequestedArguments || p["trackingActionType"] != "INVITATION_MANAGER_WITHDRAW" ||
						p["invitationType"] != float64(1) || p["inviterActionType"] != float64(2) || !validOpaqueID(member) || id == "" || x["disabled"] == true || len(rows) >= 10 {
						return false
					}
					rows = append(rows, sentAction{id, "urn:li:fsd_profile:" + member})
				}
			}
			for _, child := range x {
				if !visit(child, depth+1) {
					return false
				}
			}
		}
		return true
	}
	valid := false
	for _, line := range bytes.Split(raw, []byte("\n")) {
		key, body, ok := bytes.Cut(line, []byte(":"))
		if !ok || !rscRowID(key) || len(body) == 0 {
			continue
		}
		if body[0] == 'E' {
			return nil, false
		}
		if body[0] != '[' && body[0] != '{' {
			continue
		}
		var v any
		if json.Unmarshal(body, &v) != nil || !visit(v, 0) {
			return nil, false
		}
		valid = true
	}
	return rows, valid
}
