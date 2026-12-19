package linkedin

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

func analyticsHTML(b []byte, visit func(*html.Node)) {
	root, err := html.Parse(bytes.NewReader(b))
	if err != nil {
		return
	}
	for n := range root.Descendants() {
		visit(n)
	}
}

func label(n *html.Node) string {
	var b strings.Builder
	for child := range n.Descendants() {
		if child.Type == html.TextNode {
			b.WriteString(child.Data)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func paragraphs(root *html.Node) []string {
	var lines []string
	for n := range root.Descendants() {
		if n.Type == html.ElementNode && n.Data == "p" {
			lines = append(lines, label(n))
		}
	}
	return lines
}

func countValue(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.ReplaceAll(s, ",", ""), 10, 64)
	return n, err == nil && n >= 0
}

var (
	trendIcon  = regexp.MustCompile(`"children":"\$L([a-f0-9]{1,8})"`)
	signRecord = regexp.MustCompile(`([a-f0-9]{1,8}):\["\$","[^"]+",null,\{"display":"block","imageId":[0-9]+,[^{}]{0,200}"color":"(positive|negative)"`)
)

func pageScripts(n *html.Node, out *strings.Builder) {
	if n.Data == "script" && n.FirstChild != nil {
		s := n.FirstChild.Data
		if content, ok := strings.CutPrefix(s, "window.__como_rehydration__.push('"); ok {
			text, _, _ := strings.Cut(content, "')")
			out.WriteString(strings.ReplaceAll(text, `\"`, `"`))
		}
	}
}

// Match the icon referenced by this percentage. Never guess the sign from
// the order of icons, class names or an unrelated card.
func signedChange(s, pct string) *float64 {
	if !strings.HasSuffix(pct, "%") {
		return nil
	}
	value, err := strconv.ParseFloat(strings.TrimSuffix(pct, "%"), 64)
	if err != nil || value < 0 || value > 1e12 {
		return nil
	}
	if value == 0 {
		return &value
	}
	icons := map[string]string{}
	for _, m := range signRecord.FindAllStringSubmatch(s, -1) {
		icons[m[1]] = m[2]
	}
	sign := ""
	target := `"children":["` + pct + `"]`
	for i := strings.Index(s, target); i >= 0; i = strings.Index(s, target) {
		refs := trendIcon.FindAllStringSubmatch(s[max(0, i-390):i], -1)
		if len(refs) > 0 {
			next := icons[refs[len(refs)-1][1]]
			if next != "" && sign != "" && next != sign {
				return nil
			}
			if next != "" {
				sign = next
			}
		}
		s = s[i+len(target):]
	}
	if sign == "" {
		return nil
	}
	if sign == "negative" {
		value = -value
	}
	return &value
}

func (r *AnalyticsReport) overview(b []byte) bool {
	var scripts strings.Builder
	var root *html.Node
	analyticsHTML(b, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		pageScripts(n, &scripts)
		if n.Data == "main" {
			root = n
		}
	})
	if root == nil {
		return false
	}
	paths := map[string]string{creatorAnalytics + "audience/": "total_followers", creatorAnalytics + "content/": "impressions", viewsPage: "profile_viewers", appearancesPage: "search_appearances"}
	for a := range root.Descendants() {
		if a.Type != html.ElementNode || a.Data != "a" {
			continue
		}
		for _, attr := range a.Attr {
			if attr.Key != "href" {
				continue
			}
			path, _, _ := strings.Cut(strings.TrimPrefix(attr.Val, baseURL), "?")
			key := paths[path]
			if key == "" {
				continue
			}
			p := paragraphs(a)
			if len(p) < 2 {
				continue
			}
			period, comparison := "last 7 days", "prior 7 days"
			idx := 1
			if key == "search_appearances" {
				if len(p) < 3 || !strings.HasPrefix(p[0], "Search appearances ") || !strings.HasPrefix(p[1], "vs. ") {
					continue
				}
				idx = 2
				period, comparison = strings.TrimPrefix(p[0], "Search appearances "), strings.TrimPrefix(p[1], "vs. ")
			}
			value, ok := countValue(p[idx])
			if !ok {
				continue
			}
			m := AnalyticsMetric{Value: value, Period: period, Comparison: comparison}
			if len(p) > idx+1 {
				m.ChangePercent = signedChange(scripts.String(), p[idx+1])
			}
			r.Metrics[key] = m
		}
	}
	return len(r.Metrics) == 4
}

type chartDatum struct {
	X int64  `json:"x"`
	Y *int64 `json:"y"`
}

func chartSeries(s, name string) [][]chartDatum {
	var sets [][]chartDatum
	const key = `"series":`
	for {
		_, rest, ok := strings.Cut(s, key)
		if !ok || len(sets) > 2 {
			break
		}
		s = rest
		if !strings.HasPrefix(rest, `[{"name":"`+name+`"`) {
			continue
		}
		var items []struct {
			Name string
			Data []chartDatum
		}
		if json.NewDecoder(strings.NewReader(rest)).Decode(&items) == nil && len(items) == 1 && items[0].Name == name {
			sets = append(sets, items[0].Data)
		}
	}
	return sets
}

func points(data []chartDatum, start, end time.Time) []AnalyticsPoint {
	if len(data) < 1 || len(data) > 366 {
		return nil
	}
	out := make([]AnalyticsPoint, 0, len(data))
	var last time.Time
	for _, d := range data {
		t := time.UnixMilli(d.X).UTC()
		if d.Y == nil || *d.Y < -1e15 || *d.Y > 1e15 || !t.After(last) || t.Before(start) || t.After(end) || t != t.Truncate(24*time.Hour) {
			return nil
		}
		out = append(out, AnalyticsPoint{Date: t.Format(time.DateOnly), Value: *d.Y})
		last = t
	}
	return out
}

// The order of the charts varies. Accept a pair only if the second is
// exactly the running sum of the first on the requested UTC interval.
func dailySeries(s, name string, start, end time.Time) []AnalyticsPoint {
	pair := chartSeries(s, name)
	if len(pair) != 2 {
		return nil
	}
	a, b := points(pair[0], start, end), points(pair[1], start, end)
	if len(a) != int(end.Sub(start)/(24*time.Hour))+1 || len(b) != len(a) {
		return nil
	}
	for range 2 {
		var sum int64
		ok := true
		for i := range a {
			sum += a[i].Value
			if sum != b[i].Value {
				ok = false
				break
			}
			a[i].Cumulative = &b[i].Value
		}
		if ok {
			return a
		}
		a, b = b, a
	}
	return nil
}

func (r *AnalyticsReport) creator(b []byte, start, end time.Time) bool {
	r.Interval = "day"
	var script strings.Builder
	var p []string
	analyticsHTML(b, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		if n.Data == "main" {
			p = paragraphs(n)
		}
		pageScripts(n, &script)
	})
	s := script.String()
	key, head, title := "total_followers", "Follower growth", "Total followers"
	series := map[string]string{"new_followers": "New followers"}
	if r.View == "content" {
		key, head, title = "impressions", "Content performance", "Impressions"
		series = map[string]string{"impressions": "Impressions", "engagements": "Engagements"}
	}
	i := slices.Index(p, head)
	if i < 0 || len(p) < i+3 || p[i+2] != title {
		return false
	}
	value, ok := countValue(p[i+1])
	if !ok {
		return false
	}
	m := AnalyticsMetric{Value: value}
	if len(p) > i+4 && strings.HasPrefix(p[i+4], "vs. prior ") {
		m.ChangePercent = signedChange(s, p[i+3])
		m.Comparison = strings.TrimPrefix(p[i+4], "vs. ")
	}
	r.Metrics[key] = m
	for k, name := range series {
		data := dailySeries(s, name, start, end)
		if data == nil {
			return false
		}
		r.Series[k] = data
		if k == "new_followers" {
			r.Metrics[k] = AnalyticsMetric{Value: *data[len(data)-1].Cumulative}
		}
	}
	if r.View == "content" {
		i = slices.Index(p, "Social engagements")
		if i < 1 {
			return false
		}
		for name, key := range map[string]string{"Social engagements": "engagements", "Reactions": "reactions", "Comments": "comments", "Reposts": "reposts", "Saves": "saves", "Sends on LinkedIn": "sends"} {
			idx := i - 1
			if name != "Social engagements" {
				j := slices.Index(p[i:min(len(p), i+12)], name)
				if j < 0 {
					r.Unavailable = append(r.Unavailable, key)
					continue
				}
				idx = i + j + 1
			}
			if idx >= len(p) {
				return false
			}
			v, valid := countValue(p[idx])
			if !valid {
				return false
			}
			r.Metrics[key] = AnalyticsMetric{Value: v}
		}
	}
	return true
}
