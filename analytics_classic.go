package linkedin

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// The classic pages embed multiple unrelated collections, including
// recommendations. Follow only card references from the requested report.
func (r *AnalyticsReport) classic(b []byte) bool {
	ok := false
	analyticsHTML(b, func(n *html.Node) {
		if ok || n.Type != html.ElementNode || n.Data != "code" || n.FirstChild == nil {
			return
		}
		var root map[string]any
		if json.Unmarshal([]byte(n.FirstChild.Data), &root) != nil {
			return
		}
		ref := map[string]any{}
		for _, item := range elements(root, "included") {
			if id := textField(item, "entityUrn"); id != "" {
				ref[id] = item
			}
		}
		data := field(root, "data", "data")
		if r.View == "top_posts" {
			reports := elements(data, "premiumDashLibraViewByTargetEntity", "elements")
			if len(reports) == 1 {
				ok = r.posts(reports[0], ref)
			}
		} else {
			for _, id := range elements(data, "premiumDashAnalyticsViewByAnalyticsEntity", "*elements") {
				if urn, yes := id.(string); yes && r.appearances(ref[urn], ref) {
					ok = true
					return
				}
			}
		}
	})
	return ok
}

func (r *AnalyticsReport) posts(report any, ref map[string]any) bool {
	var metric, period string
	for _, f := range elements(report, "filter") {
		switch textField(f, "filterGroup", "title", "text") {
		case "Metric type":
			metric = strings.ToLower(textField(f, "filterGroup", "text", "text"))
		case "Date range":
			period = textField(f, "filterGroup", "text", "text")
		}
	}
	start, _ := time.Parse(time.DateOnly, r.StartDate)
	end, _ := time.Parse(time.DateOnly, r.EndDate)
	days := int(end.Sub(start)/(24*time.Hour)) + 1
	// LinkedIn elides the second month on a same-month custom range.
	// A rolling label cannot prove an arbitrary historical range.
	matches := period == start.Format("January 2")+" - "+end.Format("January 2")
	if start.Year() == end.Year() && start.Month() == end.Month() {
		matches = matches || period == start.Format("January 2")+" - "+end.Format("2")
	}
	if !r.customRange && period == "Past "+strconv.Itoa(days)+" days" {
		matches = true
	}
	if metric != r.RankedBy || !matches {
		return false
	}
	posts := []AnalyticsPost{}
	found := false
	for _, id := range elements(report, "*card") {
		key, _ := id.(string)
		for _, comp := range elements(ref[key], "components") {
			items := elements(comp, "leiaComponent", "analyticsObjectList", "items")
			if items == nil {
				continue
			}
			found = true
			for _, v := range items {
				obj := field(v, "content", "analyticsMiniUpdateItem")
				u := ref[textField(obj, "*miniUpdate")]
				urn := textField(u, "metadata", "backendUrn")
				n, ok := countValue(textField(obj, "ctaItem", "title"))
				if !ok || !strings.HasPrefix(urn, "urn:li:activity:") || !numericID(strings.TrimPrefix(urn, "urn:li:activity:")) {
					return false
				}
				posts = append(posts, AnalyticsPost{ActivityURN: urn, URL: baseURL + "/feed/update/" + urn + "/", Value: n})
			}
		}
	}
	r.TopPosts = &posts
	return found
}

var sectionValue = regexp.MustCompile(`^([0-9,]+) \(([0-9.]+%)\)$`)

func (r *AnalyticsReport) appearances(view any, ref map[string]any) bool {
	if textField(view, "title", "text") != "Profile appearances" {
		return false
	}
	period, _, _ := strings.Cut(strings.TrimPrefix(textField(view, "subtitle", "text"), "How often your profile appeared across LinkedIn between "), ".")
	for _, section := range elements(view, "sections") {
		for _, id := range elements(section, "*card") {
			key, _ := id.(string)
			for _, comp := range elements(ref[key], "components") {
				for _, items := range [][]any{elements(comp, "summary", "keyMetrics", "items"), elements(comp, "infoList", "items")} {
					for _, item := range items {
						name := map[string]string{"All appearances": "all_appearances", "Search appearances": "search_appearances", "Impressions": "profile_impressions", "Clicks": "profile_clicks", "Avg view time": "average_view_time"}[strings.TrimSpace(textField(item, "description", "text"))]
						if name == "" {
							continue
						}
						m := AnalyticsMetric{Period: period, Comparison: textField(item, "valuePercentageDescription")}
						if name != "all_appearances" && name != "search_appearances" {
							m.Period = "past 90 days"
						}
						title := textField(item, "title", "text")
						if name == "average_view_time" {
							d, e := time.ParseDuration(strings.ReplaceAll(title, " ", ""))
							if e != nil || d < 0 {
								continue
							}
							m.Value, m.Unit = int64(d.Seconds()), "seconds"
						} else {
							v, ok := countValue(title)
							if !ok {
								continue
							}
							m.Value = v
						}
						if pct, ok := field(item, "valuePercentageChange").(float64); ok {
							m.ChangePercent = &pct
						}
						r.Metrics[name] = m
					}
				}
				chart := field(comp, "barChartModule")
				var dimension string
				for _, filter := range elements(chart, "dropdown", "items") {
					if field(filter, "selected") == true {
						dimension = map[string]string{"SURFACE": "surface", "CLICK": "clicks_by_section", "IMPRESSION": "impressions_by_section", "OCCUPATION": "job_title", "ORGANIZATION": "company", "SEARCH_KEYWORD": "search_keyword"}[textField(filter, "value", "dimensionType")]
					}
				}
				if dimension == "" {
					continue
				}
				for _, d := range elements(chart, "dataPoints") {
					label, value := textField(d, "xLabel", "text"), textField(d, "yFormattedValue", "text")
					row := AnalyticsSegment{Label: label, Share: value}
					if m := sectionValue.FindStringSubmatch(value); m != nil {
						if n, ok := countValue(m[1]); ok {
							row.Count, row.Share = &n, m[2]
						}
					}
					if label != "" && percentLabel.MatchString(row.Share) {
						r.Breakdowns[dimension] = append(r.Breakdowns[dimension], row)
					}
				}
			}
		}
	}
	_, ok := r.Metrics["search_appearances"]
	return ok
}
