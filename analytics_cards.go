package linkedin

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

func field(o any, keys ...string) any {
	for _, k := range keys {
		m, _ := o.(map[string]any)
		o = m[k]
	}
	return o
}
func textField(o any, keys ...string) string { v, _ := field(o, keys...).(string); return v }
func elements(o any, keys ...string) []any   { v, _ := field(o, keys...).([]any); return v }

type cardRows map[string]any

func parseCards(b []byte) cardRows {
	rows := cardRows{}
	for _, line := range bytes.Split(b, []byte("\n")) {
		id, data, ok := bytes.Cut(line, []byte(":"))
		if !ok || len(id) == 0 || !rscRowID(id) {
			continue
		}
		var v any
		if json.Unmarshal(data, &v) == nil {
			if _, dup := rows[string(id)]; dup {
				return nil
			}
			rows[string(id)] = v
		}
	}
	response := field(rows["0"], "response")
	if textField(response, "$type") != sduiServerRequestResponse || elements(response, "errors") == nil || len(elements(response, "errors")) != 0 || showsErrorToast(field(response, "completionAction")) {
		return nil
	}
	return rows
}
func (rows cardRows) resolve(o any) any {
	if v, ok := o.(string); ok && strings.HasPrefix(v, "$") {
		return rows[strings.TrimPrefix(v[1:], "L")]
	}
	return o
}

// Walk a single component without executing actions. The request carries
// separate replacement trees for inactive filters and for mobile layouts.
func walkCard(o any, visit func(map[string]any), depth int) {
	if depth > 80 {
		return
	}
	switch t := o.(type) {
	case []any:
		for _, v := range t {
			walkCard(v, visit, depth+1)
		}
	case map[string]any:
		visit(t)
		for _, v := range t {
			walkCard(v, visit, depth+1)
		}
	}
}

// Only rendered children and text props can provide a label. Keep opaque
// references, tracking data, button payloads and hidden text out of results.
func (rows cardRows) render(o any) []string {
	var out []string
	budget := 5000
	var visit func(any, int)
	visit = func(v any, d int) {
		budget--
		if d > 70 || budget < 0 {
			return
		}
		switch val := rows.resolve(v).(type) {
		case string:
			if s := strings.TrimSpace(val); s != "" && !strings.HasPrefix(s, "$") {
				out = append(out, s)
			}
		case []any:
			if len(val) == 4 && val[0] == "$" {
				visit(val[3], d+1)
				return
			}
			for _, x := range val {
				visit(x, d+1)
			}
		case map[string]any:
			if t := field(val, "textProps", "children"); t != nil {
				visit(t, d+1)
			} else {
				visit(val["children"], d+1)
			}
		}
	}
	visit(o, 0)
	if budget < 0 {
		return nil
	}
	return out
}

var percentLabel = regexp.MustCompile(`^(?:< ?)?(?:100|[0-9]{1,2})(?:\.[0-9]+)?%$`)

func segments(lines []string) []AnalyticsSegment {
	if len(lines) < 2 || len(lines)%2 != 0 || len(lines) > 100 {
		return nil
	}
	var out []AnalyticsSegment
	for i := 0; i < len(lines); i += 2 {
		share := strings.Trim(lines[i+1], "()")
		if !percentLabel.MatchString(share) || len(lines[i]) > 512 {
			return nil
		}
		out = append(out, AnalyticsSegment{Label: lines[i], Share: share})
	}
	return out
}

func (r *AnalyticsReport) details(b []byte) bool {
	rows := parseCards(b)
	if rows == nil {
		return false
	}
	dims := map[string]string{"Company size": "company_size", "Seniority": "seniority", "Location": "location", "Industry": "industry", "Job title": "job_title", "Company": "company"}
	for _, row := range rows {
		walkCard(row, func(m map[string]any) {
			for _, tab := range elements(m, "navLinksProps", "items") {
				var label string
				var lines []string
				walkCard(rows.resolve(tab), func(item map[string]any) {
					if p := field(item, "navItemProps", "text"); p != nil {
						if title := rows.render(p); len(title) == 1 {
							label = dims[title[0]]
						}
					}
					if key := textField(item, "key", "value", "id"); strings.HasSuffix(key, "_TOP_DEMOGRAPHICSpercentageComparisonModuleComponentRef") {
						lines = rows.render(field(item, "content", "newComponent"))
					}
				}, 0)
				if label != "" {
					if items := segments(lines); len(items) > len(r.Breakdowns[label]) {
						r.Breakdowns[label] = items
					}
				}
			}
		}, 0)
	}
	if r.View == "content" {
		for _, action := range elements(rows["0"], "response", "completionAction", "actions") {
			lines := rows.render(field(action, "value", "content", "newComponent"))
			if len(lines) == 2 && lines[1] == "Members reached" {
				if n, ok := countValue(lines[0]); ok {
					r.Metrics["members_reached"] = AnalyticsMetric{Value: n}
				}
			}
			if len(lines) == 4 && strings.HasPrefix(lines[0], "In-network") && lines[2] == "Out-of-network" {
				if v := segments(lines); len(v) > 0 {
					r.Breakdowns["network"] = v
				}
			}
		}
		if _, ok := r.Metrics["members_reached"]; !ok {
			r.Unavailable = append(r.Unavailable, "members_reached")
		}
	}
	if len(r.Breakdowns) == 0 || len(r.Breakdowns) == 1 && r.Breakdowns["network"] != nil {
		r.Unavailable = append(r.Unavailable, "demographics")
	}
	return true
}

func (r *AnalyticsReport) profile(b []byte, days int) bool {
	rows := parseCards(b)
	if rows == nil {
		return false
	}
	series := chartSeries(string(b), "Viewers")
	if len(series) != 1 || len(series[0]) == 0 {
		return false
	}
	data := series[0]
	end := time.UnixMilli(data[len(data)-1].X).UTC()
	start := end.AddDate(0, 0, 1-days)
	r.Interval = "day"
	step := 1
	// LinkedIn currently switches to week-ending points as early as day 14.
	// Recognize either representation only with full, evenly spaced coverage.
	if days > 7 && len(data) == (days+6)/7 {
		step = 7
		r.Interval = "week"
	}
	if (days+step-1)/step != len(data) {
		return false
	}
	pts := points(data, start, end)
	if len(pts) == 0 {
		return false
	}
	for i, v := range pts {
		if v.Date != end.AddDate(0, 0, -step*(len(pts)-1-i)).Format(time.DateOnly) {
			return false
		}
	}
	r.Series["profile_viewers"] = pts
	r.StartDate, r.EndDate = start.Format(time.DateOnly), end.Format(time.DateOnly)
	for _, action := range elements(rows["0"], "response", "completionAction", "actions") {
		l := rows.render(field(action, "value", "content", "newComponent"))
		if n := slices.Index(l, "Profile viewers"); n > 0 {
			if count, ok := countValue(l[n-1]); ok {
				m := AnalyticsMetric{Value: count}
				if n+2 < len(l) && strings.HasPrefix(l[n+2], "vs. prior ") {
					m.Comparison = strings.TrimPrefix(l[n+2], "vs. ")
					m.ChangePercent = signedChange(string(b), l[n+1])
				}
				r.Metrics["profile_viewers"] = m
			}
		}
	}
	if _, ok := r.Metrics["profile_viewers"]; !ok {
		return false
	}
	for _, row := range rows {
		l := rows.render(row)
		if slices.Contains(l, "Highlights") {
			for k, v := range map[string]string{"Top location": "location", "Top industry": "industry", "Top company": "company"} {
				if i := slices.Index(l, k); i > 0 && l[i-1] != "Highlights" && len(l[i-1]) <= 256 {
					if r.Highlights == nil {
						r.Highlights = map[string]string{}
					}
					r.Highlights[v] = l[i-1]
				}
			}
		}
	}
	walkCard(rows["0"], func(m map[string]any) {
		if textField(m, "key", "value", "id") == "WvmpBarChartAreaSlot" {
			if v := segments(rows.render(field(m, "content", "newComponent"))); len(v) > len(r.Breakdowns["company"]) {
				r.Breakdowns["company"] = v
			}
		}
	}, 0)
	return true
}

var viewerSlug = regexp.MustCompile(`^[a-zA-Z0-9_-]{2,125}$`)
var viewerTime = regexp.MustCompile(`^Viewed (?:[0-9]+[a-z]+ ago|just now)$`)

func visibleViewers(b []byte, days int) (*ProfileViewerPage, error) {
	rows := parseCards(b)
	var list any
	for _, a := range elements(rows["0"], "response", "completionAction", "actions") {
		if textField(a, "value", "key", "value", "id") != "WvmpEntityList" {
			continue
		}
		component := rows.resolve(field(a, "value", "content", "newComponent"))
		if x := elements(component); len(x) == 4 && textField(x[3], "viewTrackingSpecs", "viewName") == "viewer-list" {
			list = component
		}
	}
	if list == nil {
		return nil, ErrParseFailed
	}
	// Only follow the visible list tree. Provider responses can include
	// detached components, recommendations and other inactive UI.
	candidates := []any{}
	seenRefs := map[string]bool{}
	var visit func(any, int)
	visit = func(v any, depth int) {
		if depth > 80 {
			return
		}
		if key, ok := v.(string); ok {
			if !strings.HasPrefix(key, "$") || seenRefs[key] {
				return
			}
			seenRefs[key] = true
			v = rows.resolve(v)
			if v != nil {
				candidates = append(candidates, v)
			}
		}
		switch x := v.(type) {
		case []any:
			if len(x) == 4 && x[0] == "$" {
				visit(x[3], depth+1)
				return
			}
			for _, child := range x {
				visit(child, depth+1)
			}
		case map[string]any:
			for _, k := range []string{"children", "items", "item"} {
				if child := x[k]; child != nil {
					visit(child, depth+1)
				}
			}
		}
	}
	visit(list, 0)
	page := &ProfileViewerPage{Days: days, Viewers: []ProfileViewer{}}
	type item struct {
		pos int
		v   ProfileViewer
	}
	var items []item
	for _, row := range candidates {
		var slug string
		var pos int
		var identified bool
		walkCard(row, func(m map[string]any) {
			if m["viewName"] == "viewer-list-item" {
				if p, ok := field(m, "semanticPosition", "verticalPosition").(float64); ok && p >= 0 && p < 10000 {
					identified = true
					pos = int(p)
				}
			}
			if url := textField(m, "url"); strings.HasPrefix(url, "/in/") {
				p := field(m, "requestedArguments", "payload")
				name := textField(p, "vanityName")
				if field(p, "isVanityNameResolved") == true && viewerSlug.MatchString(name) && url == "/in/"+name+"/" {
					slug = name
				}
			}
		}, 0)
		if !identified || slug == "" {
			continue
		}
		l := rows.render(row)
		if len(l) < 5 || l[0] != l[1] || !strings.HasPrefix(l[2], "• ") || !viewerTime.MatchString(l[4]) {
			continue
		}
		name := strings.ToLower(l[0])
		if name == "linkedin member" || strings.HasPrefix(name, "someone") || strings.Contains(name, "anonymous") || strings.Contains(name, "private mode") {
			continue
		}
		items = append(items, item{pos, ProfileViewer{Name: l[0], ProfileURL: baseURL + "/in/" + slug + "/", Headline: l[3], Viewed: l[4]}})
	}
	slices.SortFunc(items, func(a, b item) int { return a.pos - b.pos })
	seen := map[string]bool{}
	for _, i := range items {
		if !seen[i.v.ProfileURL] {
			page.Viewers = append(page.Viewers, i.v)
			seen[i.v.ProfileURL] = true
		}
	}
	return page, nil
}
