package linkedin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

const (
	groupPrefix       = "urn:li:fsd_group:"
	groupType         = "com.linkedin.voyager.dash.groups.Group"
	myGroupsQuery     = "voyagerGroupsDashGroups.7d3258ae42ab3a58a4233e2cbe4ad13e"
	groupUpdatesQuery = "voyagerFeedDashGroupsUpdates.42b722995f2477fa5a9e6797dbd28281"
)

func validGroupID(id string) bool { return numericID(id) && len(id) <= 19 && id[0] != '0' }
func groupURL(id string) string   { return baseURL + "/groups/" + id + "/" }
func extractGroupID(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Scheme != "https" || u.Host != "www.linkedin.com" {
		return ""
	}
	id, ok := strings.CutPrefix(strings.TrimSuffix(u.EscapedPath(), "/"), "/groups/")
	if !ok || !validGroupID(id) {
		return ""
	}
	return id
}

// Only the group page's explicit viewer link can establish membership.
// Owner, moderator and connection records appear alongside the viewer.
type groupRecord struct {
	Type        string   `json:"$type"`
	URN         string   `json:"entityUrn"`
	Name        string   `json:"name"`
	Description flexText `json:"description"`
	Rules       flexText `json:"rules"`
	Members     int      `json:"memberCount"`
	Public      *bool    `json:"publicVisibility"`
	Direct      *bool    `json:"directJoinEnabled"`
	Moderated   *bool    `json:"postApprovalEnabled"`
	Viewer      string   `json:"*viewerGroupMembership"`
	ViewerURN   string   `json:"viewerGroupMembershipUrn"`
}

func (r groupRecord) group(id string) (*Group, error) {
	if !validGroupID(id) || r.Type != groupType || r.URN != groupPrefix+id || strings.TrimSpace(r.Name) == "" || r.Members < 0 {
		return nil, ErrParseFailed
	}
	return &Group{ID: id, GroupURL: groupURL(id), URN: r.URN, Name: r.Name, Description: string(r.Description), Rules: string(r.Rules), MemberCount: r.Members,
		IsPrivate: r.Public != nil && !*r.Public, PublicVisibility: r.Public, DirectJoinEnabled: r.Direct, PostApprovalEnabled: r.Moderated, Membership: "unknown"}, nil
}

// GetGroup returns membership only for a verified viewer and this exact group.
func (c *Client) GetGroup(ctx context.Context, id string) (*Group, error) {
	if !validGroupID(id) {
		return nil, ErrInvalidParams
	}
	viewer := c.VerifiedMemberURN()
	raw, e := c.makeRequest(ctx, apiBase+"/voyagerGroupsDashGroups/"+url.QueryEscape(groupPrefix+id)+"?decorationId=com.linkedin.voyager.dash.deco.groups.GroupDetailPage-44&isGroupEntityPage=true")
	if e != nil {
		return nil, e
	}
	var resp struct {
		Data     groupRecord
		Included []struct {
			URN        string `json:"entityUrn"`
			Type       string `json:"$type"`
			Group      string `json:"groupUrn"`
			Profile    string `json:"profileUrn"`
			GroupRef   string `json:"*group"`
			ProfileRef string `json:"*profile"`
			Status     string
		}
		Errors []json.RawMessage
	}
	if json.Unmarshal(raw, &resp) != nil || len(resp.Errors) > 0 {
		return nil, ErrParseFailed
	}
	r := resp.Data
	g, e := r.group(id)
	if e != nil {
		return nil, e
	}
	if viewer == "" || r.Viewer == "" {
		return g, nil
	}
	if r.ViewerURN != "" && r.ViewerURN != r.Viewer {
		return nil, ErrParseFailed
	}
	seen := false
	for _, v := range resp.Included {
		if v.URN != r.Viewer {
			continue
		}
		if seen || v.Type != groupType+"Membership" || v.Group != g.URN || v.Profile != viewer || v.GroupRef != "" && v.GroupRef != g.URN || v.ProfileRef != "" && v.ProfileRef != viewer {
			return nil, ErrParseFailed
		}
		seen = true
		switch v.Status {
		case "MEMBER", "MANAGER", "OWNER":
			g.Membership = "member"
			g.IsMember = true
		case "NON_MEMBER":
			g.Membership = "not_member"
		case "REQUESTED", "PENDING":
			g.Membership = "pending"
		case "INVITED":
			g.Membership = "invited"
		}
	}
	return g, nil
}

// groupPage follows only the ordered references in the requested collection.
// The other entities include suggestions, promotions and unrelated groups.
func (c *Client) groupPage(ctx context.Context, q, variables, key string) ([]json.RawMessage, error) {
	b, e := c.makeRequest(ctx, apiBase+"/graphql?includeWebMetadata=true&variables="+variables+"&queryId="+q)
	if e != nil {
		return nil, e
	}
	var res struct {
		Data struct {
			Data   map[string]json.RawMessage
			Errors []json.RawMessage
		}
		Included []json.RawMessage
		Errors   []json.RawMessage
	}
	if json.Unmarshal(b, &res) != nil || len(res.Errors)+len(res.Data.Errors) > 0 {
		return nil, ErrParseFailed
	}
	var page struct {
		Refs []string `json:"*elements"`
	}
	if json.Unmarshal(res.Data.Data[key], &page) != nil || page.Refs == nil {
		return nil, ErrParseFailed
	}
	lookup := map[string]json.RawMessage{}
	for _, id := range page.Refs {
		if id == "" {
			return nil, ErrParseFailed
		}
		lookup[id] = nil
	}
	for _, raw := range res.Included {
		var v struct {
			URN string `json:"entityUrn"`
		}
		if json.Unmarshal(raw, &v) != nil {
			return nil, ErrParseFailed
		}
		if prev, ok := lookup[v.URN]; ok {
			if prev != nil {
				return nil, ErrParseFailed
			}
			lookup[v.URN] = raw
		}
	}
	rows := make([]json.RawMessage, 0, len(page.Refs))
	for _, id := range page.Refs {
		if lookup[id] == nil {
			return nil, ErrParseFailed
		}
		rows = append(rows, lookup[id])
		delete(lookup, id)
	}
	return rows, nil
}

func (c *Client) groupViewer(ctx context.Context) (string, error) {
	if viewer := c.VerifiedMemberURN(); viewer != "" {
		return viewer, nil
	}
	me, e := c.GetMe(ctx)
	if e != nil {
		return "", e
	}
	return me.URN, nil
}

// GetMyGroups lists the first page of approved memberships.
func (c *Client) GetMyGroups(ctx context.Context) ([]Group, error) {
	return c.ListMyGroups(ctx, 0, 50)
}

func (c *Client) ListMyGroups(ctx context.Context, start, count int) ([]Group, error) {
	if start < 0 || count < 1 || count > 50 {
		return nil, ErrInvalidParams
	}
	viewer, e := c.groupViewer(ctx)
	if e != nil {
		return nil, e
	}
	vars := fmt.Sprintf("(start:%d,count:%d,membershipStatuses:List(MEMBER,MANAGER,OWNER),profileUrn:%s)", start, count, url.QueryEscape(viewer))
	rows, e := c.groupPage(ctx, myGroupsQuery, vars, "groupsDashGroupsByMember")
	if e != nil {
		return nil, e
	}
	groups := make([]Group, 0, len(rows))
	for _, raw := range rows {
		var r groupRecord
		if json.Unmarshal(raw, &r) != nil {
			return nil, ErrParseFailed
		}
		g, e := r.group(strings.TrimPrefix(r.URN, groupPrefix))
		if e != nil {
			return nil, e
		}
		g.Membership = "member"
		g.IsMember = true
		groups = append(groups, *g)
	}
	return groups, nil
}
