package linkedin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// SearchGroups searches for LinkedIn groups matching the given keywords.
// Uses the same GraphQL search infrastructure as SearchPeople.
func (c *Client) SearchGroups(ctx context.Context, p GroupSearchParams) ([]Group, error) {
	if p.Start < 0 {
		return nil, ErrInvalidParams
	}
	count := p.Count
	if count <= 0 {
		count = 10
	}
	if count > 49 {
		count = 49
	}

	filters := []string{filterEntry("resultType", []string{"GROUPS"})}

	var queryParts []string
	if p.Keywords != "" {
		queryParts = append(queryParts, fmt.Sprintf("keywords:%s", url.QueryEscape(p.Keywords)))
	}
	queryParts = append(queryParts, "flagshipSearchIntent:SEARCH_SRP")
	queryParts = append(queryParts, fmt.Sprintf("queryParameters:List(%s)", strings.Join(filters, ",")))
	queryParts = append(queryParts, "includeFiltersInResponse:false")

	variables := fmt.Sprintf("(start:%d,count:%d,origin:FACETED_SEARCH,query:(%s))",
		p.Start, count, strings.Join(queryParts, ","))

	reqURL := fmt.Sprintf("%s/graphql?queryId=%s&includeWebMetadata=true&variables=%s",
		apiBase, c.searchQueryID, variables)

	body, err := c.makeRequest(ctx, reqURL)
	if err != nil {
		return nil, err
	}

	var resp searchAPIResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrParseFailed, err)
	}

	if resp.Data.Data.SearchDashClustersByAll.Elements == nil {
		return nil, ErrParseFailed
	}
	seen := map[string]bool{}
	groups := make([]Group, 0)
	for i := range resp.Included {
		ent := &resp.Included[i]
		if ent.Type != typeEntityResult {
			continue
		}
		if ent.Title == nil {
			continue
		}
		id := extractGroupID(ent.NavigationURL)
		if !validGroupID(id) || seen[id] || strings.TrimSpace(string(*ent.Title)) == "" {
			continue
		}
		seen[id] = true
		g := Group{ID: id, URN: groupPrefix + id, GroupURL: groupURL(id)}
		g.Name = string(*ent.Title)

		if ent.SecondarySubtitle != nil {
			g.Description = string(*ent.SecondarySubtitle)
		}
		g.MemberSummary = flexTextString(ent.PrimarySubtitle)
		groups = append(groups, g)
		if len(groups) == count {
			break
		}
	}

	return groups, nil
}

// GetGroupMembers returns paginated members of a group.
func (c *Client) GetGroupMembers(ctx context.Context, p GroupMemberParams) ([]GroupMember, error) {
	if p.GroupID == "" {
		return nil, fmt.Errorf("%w: group ID required", ErrInvalidParams)
	}
	count := p.Count
	if count <= 0 {
		count = 10
	}

	reqURL := fmt.Sprintf("%s/groups/groups/%s/members?q=group&start=%d&count=%d",
		apiBase, url.PathEscape(p.GroupID), p.Start, count)
	if p.Role != "" {
		reqURL += "&role=" + p.Role
	}

	body, err := c.makeRequest(ctx, reqURL)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Elements []json.RawMessage `json:"elements"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrParseFailed, err)
	}

	members := make([]GroupMember, 0, len(resp.Elements))
	for _, raw := range resp.Elements {
		var elem map[string]interface{}
		if err := json.Unmarshal(raw, &elem); err != nil {
			continue
		}
		m := GroupMember{}
		if urn, ok := elem["entityUrn"].(string); ok {
			m.URN = urn
		}
		if profile, ok := elem["*member"].(string); ok {
			m.ProfileURN = profile
		}
		if role, ok := elem["role"].(string); ok {
			m.Role = role
		}
		if mp, ok := elem["miniProfile"].(map[string]interface{}); ok {
			if fn, ok := mp["firstName"].(string); ok {
				m.FirstName = fn
			}
			if ln, ok := mp["lastName"].(string); ok {
				m.LastName = ln
			}
			if hl, ok := mp["occupation"].(string); ok {
				m.Headline = hl
			}
		}
		members = append(members, m)
	}

	return members, nil
}

// LeaveGroup removes the authenticated user from a group.
func (c *Client) LeaveGroup(ctx context.Context, groupID string) error {
	if groupID == "" {
		return fmt.Errorf("%w: group ID required", ErrInvalidParams)
	}
	reqURL := fmt.Sprintf("%s/groups/groups/%s/members?action=leave", apiBase, url.PathEscape(groupID))
	_, err := c.makePostRequest(ctx, reqURL, []byte("{}"))
	return err
}

// CreateGroupPost posts a plain-text message to a group. Requires membership.
func (c *Client) CreateGroupPost(ctx context.Context, p CreateGroupPostParams) error {
	if p.GroupID == "" {
		return fmt.Errorf("%w: group ID required", ErrInvalidParams)
	}
	if p.Text == "" {
		return ErrPostEmpty
	}

	reqURL := fmt.Sprintf("%s/groups/groups/%s/posts", apiBase, p.GroupID)
	payload := map[string]interface{}{
		"commentary": map[string]string{"text": p.Text},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRequestFailed, err)
	}

	_, err = c.makePostRequest(ctx, reqURL, data)
	return err
}
