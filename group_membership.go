package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrGroupState = errors.New("linkedin: group name or membership does not permit a request")

// GroupJoinResult describes what the viewer can verify. A 2xx alone cannot
// establish either pending or member. An unknown outcome must not be replayed.
type GroupJoinResult struct {
	GroupID    string `json:"group_id"`
	Membership string `json:"membership"`
	Dispatched bool   `json:"dispatched"`
}

// RequestGroupMembership verifies the caller's selected group and profile,
// sends at most once, then reads the viewer's own membership again.
func (c *Client) RequestGroupMembership(ctx context.Context, sender, id, name string) (GroupJoinResult, error) {
	result := GroupJoinResult{GroupID: id, Membership: "unknown"}
	if !validGroupID(id) || strings.TrimSpace(name) == "" {
		return result, ErrInvalidParams
	}
	if e := c.activitySender(sender); e != nil {
		return result, e
	}
	group, e := c.GetGroup(ctx, id)
	if e != nil {
		return result, e
	}
	if group.Name != name {
		return result, ErrGroupState
	}
	switch group.Membership {
	case "pending", "member":
		result.Membership = group.Membership
		return result, nil
	case "not_member":
	default:
		return result, ErrGroupState
	}
	body, _ := json.Marshal(map[string]string{"actionType": "SEND_REQUEST", "groupUrn": group.URN, "profileUrn": sender})
	endpoint := apiBase + "/voyagerGroupsDashGroupMemberships?action=updateMembership"
	_, _, e = c.doWriteAs(ctx, "POST", endpoint, body, func() error { return c.activitySender(sender) }, func(h map[string]string) { c.applyVoyagerHeaders(h, endpoint, true) }, true)
	var write *WriteError
	result.Dispatched = e == nil || errors.As(e, &write)
	if e != nil {
		return result, e
	}
	after, e := c.GetGroup(ctx, id)
	if e != nil {
		return result, errors.Join(ErrWriteUnknown, e)
	}
	if after.Membership != "member" && after.Membership != "pending" {
		return result, ErrWriteUnknown
	}
	result.Membership = after.Membership
	return result, nil
}

// JoinGroup is the original convenience method. Use RequestGroupMembership for
// a receipt and to bind a request to a previously reviewed name and sender.
func (c *Client) JoinGroup(ctx context.Context, id string) error {
	if !validGroupID(id) {
		return ErrInvalidParams
	}
	viewer, e := c.groupViewer(ctx)
	if e != nil {
		return e
	}
	g, e := c.GetGroup(ctx, id)
	if e != nil {
		return e
	}
	_, e = c.RequestGroupMembership(ctx, viewer, id, g.Name)
	return e
}

// GetGroupPosts reads a bounded page in LinkedIn's group feed order. Exclude
// promotions and references to other groups, even on an otherwise valid page.
func (c *Client) GetGroupPosts(ctx context.Context, p GroupPostParams) ([]GroupPost, error) {
	if !validGroupID(p.GroupID) || p.Start < 0 || p.Count < 0 || p.Count > 50 || p.SortBy != "" && p.SortBy != "RECENT" {
		return nil, ErrInvalidParams
	}
	if p.Count == 0 {
		p.Count = 10
	}
	if _, e := c.groupViewer(ctx); e != nil {
		return nil, e
	}
	g, e := c.GetGroup(ctx, p.GroupID)
	if e != nil {
		return nil, e
	}
	if !g.IsMember {
		return nil, ErrNotMember
	}
	vars := fmt.Sprintf("(start:%d,count:%d,groupId:%s)", p.Start, p.Count, p.GroupID)
	rows, e := c.groupPage(ctx, groupUpdatesQuery, vars, "feedDashGroupsUpdatesByGroupsFeed")
	if e != nil {
		return nil, e
	}
	posts := make([]GroupPost, 0, len(rows))
	for _, row := range rows {
		var update struct {
			Type     string `json:"$type"`
			URN      string `json:"entityUrn"`
			Metadata struct {
				Group    string `json:"*group"`
				Activity string `json:"backendUrn"`
			}
			Commentary struct{ Text flexText }
			Actor      struct{ Name flexText }
		}
		if json.Unmarshal(row, &update) != nil {
			return nil, ErrParseFailed
		}
		ref := update.Metadata.Activity
		id, ok := strings.CutPrefix(ref, "urn:li:activity:")
		if !ok || !numericID(id) || update.Metadata.Group != g.URN || update.Type != "com.linkedin.voyager.dash.feed.Update" || !strings.HasPrefix(update.URN, "urn:li:fsd_update:("+ref+",GROUP_FEED,") {
			continue
		}
		if text := strings.TrimSpace(string(update.Commentary.Text)); text != "" {
			posts = append(posts, GroupPost{URN: ref, Text: text, AuthorName: string(update.Actor.Name)})
		}
		if len(posts) >= p.Count {
			break
		}
	}
	return posts, nil
}
