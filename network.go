package linkedin

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"unicode/utf8"
)

// NetworkQuery with Degree 1 and no ConnectionOf walks the full, newest-first
// connection list. All other queries are ranked, capped people searches.
type NetworkQuery struct {
	Degree       int
	Start        int
	Keywords     string
	ConnectionOf string // canonical fsd_profile URN returned by another page
}

func (p NetworkQuery) direct() bool { return p.Degree == 1 && p.ConnectionOf == "" }
func (p NetworkQuery) Validate() error {
	if p.Start < 0 || p.Start > 1_000_000 || p.Degree != 1 && p.Degree != 2 {
		return ErrInvalidParams
	}
	if p.direct() {
		if p.Keywords != "" {
			return ErrInvalidParams
		}
		return nil
	}
	if p.Start >= 1000 || len(p.Keywords) > 200 || !utf8.ValidString(p.Keywords) || strings.ContainsAny(p.Keywords, "\r\n\x00") {
		return ErrInvalidParams
	}
	if p.ConnectionOf != "" {
		if urn, e := CanonicalMemberURN(p.ConnectionOf); e != nil || urn != p.ConnectionOf {
			return ErrInvalidParams
		}
	}
	return nil
}

type NetworkMember struct {
	MemberURN     string `json:"member_urn"`
	Name          string `json:"name,omitempty"`
	Headline      string `json:"headline,omitempty"`
	Location      string `json:"location,omitempty"`
	ProfileURL    string `json:"profile_url,omitempty"`
	ConnectedAt   int64  `json:"connected_at_ms,omitempty"`
	MutualContext string `json:"mutual_context,omitempty"`
}
type NetworkPage struct {
	Degree    int             `json:"degree"`
	Source    string          `json:"source"`
	Start     int             `json:"start"`
	PageSize  int             `json:"page_size"`
	NextStart *int            `json:"next_start,omitempty"`
	Total     *int            `json:"total,omitempty"`
	Members   []NetworkMember `json:"members"`
	Omitted   int             `json:"omitted"`
}

// ReadMemberNetwork never fans out to profiles or enumerates other members'
// networks. Mutuals are filtered against the signed-in member's own network.
func (c *Client) ReadMemberNetwork(ctx context.Context, sender string, p NetworkQuery) (*NetworkPage, error) {
	if err := c.activitySender(sender); err != nil {
		return nil, err
	}
	if p.Validate() != nil || p.ConnectionOf == sender {
		return nil, ErrInvalidParams
	}
	if p.direct() {
		params := RecentConnectionsParams{Start: p.Start, Count: 49}
		b, e := c.connectionPage(ctx, params)
		if e != nil {
			return nil, e
		}
		return directNetwork(b, sender, params)
	}
	network := NetworkSecond
	if p.Degree == 1 {
		network = NetworkFirst
	}
	search := SearchParams{Network: []Network{network}, ConnectionOf: strings.TrimPrefix(p.ConnectionOf, "urn:li:fsd_profile:"), Keywords: strings.TrimSpace(p.Keywords), Start: p.Start, Count: 10}
	b, e := c.makeRequest(ctx, c.buildSearchURL(search))
	if e != nil {
		return nil, e
	}
	return networkSearch(b, sender, p)
}

func networkProfileURL(slug string) string {
	if slug == "" || len(slug) > 256 || strings.ContainsAny(slug, "/?#@\\\r\n\t ") || slug == "." || slug == ".." {
		return ""
	}
	return baseURL + "/in/" + url.PathEscape(slug) + "/"
}

func directNetwork(b []byte, sender string, p RecentConnectionsParams) (*NetworkPage, error) {
	page, err := parseRecentConnections(b, sender, p)
	if err != nil {
		return nil, err
	}
	var data struct {
		Included []struct {
			Type                                                       string `json:"$type"`
			EntityURN, FirstName, LastName, Headline, PublicIdentifier string
		}
	}
	if json.Unmarshal(b, &data) != nil {
		return nil, ErrParseFailed
	}
	out := &NetworkPage{Degree: 1, Source: "connections", Start: page.Start, PageSize: page.Count, Members: []NetworkMember{}}
	if !page.Complete {
		out.NextStart = &page.NextStart
	}
	if page.TotalKnown {
		out.Total = &page.Total
	}
	for _, v := range page.Connections {
		m := NetworkMember{MemberURN: v.RecipientURN, ConnectedAt: v.ConnectedAt}
		for _, item := range data.Included {
			if item.Type != "com.linkedin.voyager.dash.identity.profile.Profile" || item.EntityURN != v.RecipientURN {
				continue
			}
			m.Name = strings.TrimSpace(item.FirstName + " " + item.LastName)
			m.Headline = item.Headline
			m.ProfileURL = networkProfileURL(item.PublicIdentifier)
			break
		}
		out.Members = append(out.Members, m)
	}
	return out, nil
}

func networkSearch(b []byte, sender string, p NetworkQuery) (*NetworkPage, error) {
	var root map[string]any
	if json.Unmarshal(b, &root) != nil || activityError(root) || hasIdentityErrorEnvelope(root) {
		return nil, ErrParseFailed
	}
	data, _ := root["data"].(map[string]any)
	if activityError(data) || hasIdentityErrorEnvelope(data) {
		return nil, ErrParseFailed
	}
	set := field(data, "data", "searchDashClustersByAll")
	paging := field(set, "paging")
	start, ok := field(paging, "start").(float64)
	count, ok2 := field(paging, "count").(float64)
	total, ok3 := field(paging, "total").(float64)
	if !ok || !ok2 || !ok3 || start != float64(p.Start) || count != 10 || total < 0 || total > 1e9 || total != float64(int(total)) || elements(set, "elements") == nil {
		return nil, ErrParseFailed
	}
	n := int(total)
	out := &NetworkPage{Degree: p.Degree, Source: "people_search", Start: p.Start, PageSize: 10, Total: &n, Members: []NetworkMember{}}
	byID := map[string]any{}
	for _, v := range elements(root, "included") {
		if textField(v, "$type") == typeEntityResult {
			ref := textField(v, "entityUrn")
			if byID[ref] != nil {
				return nil, ErrParseFailed
			}
			byID[ref] = v
		}
	}
	distance, badge := "DISTANCE_2", "• 2nd"
	if p.Degree == 1 {
		distance, badge = "DISTANCE_1", "• 1st"
	}
	seen := map[string]bool{}
	for _, cluster := range elements(set, "elements") {
		for _, entry := range elements(cluster, "items") {
			id := textField(entry, "item", "*entityResult")
			if id == "" {
				continue
			}
			v := byID[id]
			if v == nil || seen[id] || len(seen) >= 10 {
				return nil, ErrParseFailed
			}
			seen[id] = true
			target, yes := strings.CutPrefix(id, "urn:li:fsd_entityResultViewModel:(")
			raw, tail, _ := strings.Cut(target, ",")
			urn, err := CanonicalMemberURN(raw)
			name := strings.TrimSpace(textField(v, "title", "text"))
			u, e := url.Parse(textField(v, "navigationUrl"))
			if !yes || tail != "SEARCH_SRP,DEFAULT)" || err != nil || urn == sender || urn == p.ConnectionOf || name == "" || name == "LinkedIn Member" || e != nil || u.User != nil || u.Scheme != "https" || u.Host != "www.linkedin.com" || !strings.HasPrefix(u.Path, "/in/") ||
				textField(v, "entityCustomTrackingInfo", "memberDistance") != distance || textField(v, "badgeText", "text") != badge {
				out.Omitted++
				continue
			}
			profile := networkProfileURL(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/in/"), "/"))
			if profile == "" {
				out.Omitted++
				continue
			}
			m := NetworkMember{MemberURN: urn, Name: name, ProfileURL: profile, Headline: textField(v, "primarySubtitle", "text"), Location: textField(v, "secondarySubtitle", "text")}
			for _, insight := range elements(v, "insightsResolutionResults") {
				if textField(insight, "simpleInsight", "searchActionType") == "SEE_MUTUAL_CONNECTIONS" {
					m.MutualContext = textField(insight, "simpleInsight", "title", "text")
					break
				}
			}
			out.Members = append(out.Members, m)
		}
	}
	if len(seen) == 0 && p.Start < n {
		return nil, ErrParseFailed
	}
	if next := p.Start + 10; next < min(n, 1000) {
		out.NextStart = &next
	}
	return out, nil
}
