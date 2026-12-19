package linkedin

import (
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

// postSummary reads the signed-in member's post detail page. It never follows
// profile links or includes preview text or the Premium viewer cards.
func (r *AnalyticsReport) postSummary(b []byte) bool {
	var main *html.Node
	analyticsHTML(b, func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "main" && main == nil {
			main = n
		}
	})
	if main == nil {
		return false
	}
	var lines []string
	bound := false
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			if s := strings.Join(strings.Fields(n.Data), " "); s != "" {
				lines = append(lines, s)
			}
			return
		}
		if n.Type != html.ElementNode {
			return
		}
		switch n.Data {
		case "script", "style", "template", "noscript", "svg", "aside", "nav":
			return
		}
		for _, a := range n.Attr {
			if a.Key == "hidden" || a.Key == "aria-hidden" && a.Val == "true" {
				return
			}
			if n.Data == "a" && a.Key == "href" {
				u, e := url.Parse(a.Val)
				if e == nil && u.User == nil && (u.Scheme == "" && u.Host == "" || u.Scheme == "https" && u.Host == "www.linkedin.com") && strings.TrimSuffix(u.Path, "/") == "/feed/update/"+r.PostURN {
					bound = true
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(main)
	if !bound {
		return false
	}
	discovery := slices.Index(lines, "Discovery")
	profile := slices.Index(lines, "Profile activity")
	engagement := slices.Index(lines, "Engagement")
	if discovery < 0 || profile <= discovery || engagement <= profile {
		return false
	}
	// Limit the engagement section to metric rows. Never read counts from
	// other cards or mistake the text of a post for a metric.
	end := len(lines)
	for i, s := range lines[engagement+1:] {
		if s == "Premium" || s == "Top demographics" || strings.HasPrefix(s, "Who’s viewed") || strings.HasPrefix(s, "Who's viewed") {
			end = engagement + 1 + i
			break
		}
	}
	discover := lines[discovery+1 : profile]
	impact := lines[profile+1 : engagement]
	social := lines[engagement+1 : end]
	for _, m := range []struct {
		lines      []string
		label, key string
		offset     int
	}{
		{discover, "Impressions", "impressions", -1}, {discover, "Members reached", "members_reached", -1},
		{impact, "Profile viewers from this post", "profile_viewers", -1}, {impact, "Followers gained from this post", "followers_gained", -1},
		{social, "Social engagements", "engagements", -1}, {social, "Reactions", "reactions", 1}, {social, "Comments", "comments", 1},
		{social, "Reposts", "reposts", 1}, {social, "Saves", "saves", 1}, {social, "Sends on LinkedIn", "sends", 1},
	} {
		i := slices.Index(m.lines, m.label)
		if i < 0 {
			r.Unavailable = append(r.Unavailable, m.key)
			continue
		}
		j := i + m.offset
		if j < 0 || j >= len(m.lines) || slices.Contains(m.lines[i+1:], m.label) {
			return false
		}
		n, ok := countValue(m.lines[j])
		if !ok {
			return false
		}
		r.Metrics[m.key] = AnalyticsMetric{Value: n}
	}
	if _, ok := r.Metrics["impressions"]; !ok {
		return false
	}
	if _, ok := r.Metrics["engagements"]; !ok {
		return false
	}
	for i, v := range discover {
		if strings.HasPrefix(v, "In-network") && i+3 < len(discover) && discover[i+2] == "Out-of-network" {
			if list := segments(discover[i : i+4]); len(list) == 2 {
				r.Breakdowns["network"] = list
			}
		}
	}
	if i := slices.Index(lines[end:], "Top demographics"); i >= 0 {
		dims := map[string]string{"Job title": "job_title", "Location": "location", "Seniority": "seniority", "Industry": "industry", "Company size": "company_size", "Company": "company"}
		for pos := end + i + 1; pos+2 < len(lines); pos++ {
			dim := dims[lines[pos]]
			if dim == "" || r.Breakdowns[dim] != nil {
				continue
			}
			if item := segments(lines[pos+1 : pos+3]); len(item) == 1 {
				r.Breakdowns[dim] = item
				pos += 2
			}
		}
	}
	return true
}
