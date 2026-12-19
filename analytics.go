package linkedin

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// AnalyticsQuery selects one signed-in member report. Dates are inclusive UTC
// days. Overview and search appearances have provider-defined windows.
type AnalyticsQuery struct {
	View               string
	Days               int
	StartDate, EndDate string
	Metric             string
	PostURN            string
}

// Validate rejects unsupported filters before opening a session. The viewer
// list has a separate method so aggregate grants can never fetch identities.
func (q AnalyticsQuery) Validate() error {
	_, _, _, err := q.window(time.Now().UTC())
	return err
}

func (q AnalyticsQuery) window(now time.Time) (time.Time, time.Time, string, error) {
	end := now.UTC().Truncate(24 * time.Hour)
	invalid := func() (time.Time, time.Time, string, error) { return time.Time{}, time.Time{}, "", ErrInvalidParams }
	if q.View == "post" {
		id, ok := strings.CutPrefix(q.PostURN, "urn:li:activity:")
		if !ok || !numericID(id) || q.Metric != "" || q.Days != 0 || q.StartDate != "" || q.EndDate != "" {
			return invalid()
		}
		return time.Time{}, time.Time{}, "", nil
	}
	if q.PostURN != "" {
		return invalid()
	}
	if q.Metric != "" && (q.View != "top_posts" || (q.Metric != "impressions" && q.Metric != "engagements")) {
		return invalid()
	}
	switch q.View {
	case "overview", "search_appearances":
		if q.StartDate != "" || q.EndDate != "" || q.Days != 0 {
			return invalid()
		}
		return time.Time{}, time.Time{}, "", nil
	case "audience", "content", "top_posts", "profile_views", "viewers":
	default:
		return invalid()
	}
	if q.StartDate != "" || q.EndDate != "" {
		if q.Days != 0 || q.View == "profile_views" || q.View == "viewers" {
			return invalid()
		}
		a, e1 := time.Parse(time.DateOnly, q.StartDate)
		b, e2 := time.Parse(time.DateOnly, q.EndDate)
		if e1 != nil || e2 != nil || b.Before(a) || b.After(end) || a.Before(end.AddDate(0, 0, -364)) {
			return invalid()
		}
		return a, b, "custom", nil
	}
	days := q.Days
	if days == 0 {
		days = 7
	}
	switch days {
	case 7, 14, 28, 90, 365:
	default:
		return invalid()
	}
	return end.AddDate(0, 0, 1-days), end, "past_" + strconv.Itoa(days) + "_days", nil
}

type AnalyticsMetric struct {
	Value         int64    `json:"value"`
	Unit          string   `json:"unit,omitempty"`
	Period        string   `json:"period,omitempty"`
	ChangePercent *float64 `json:"change_percent,omitempty"`
	Comparison    string   `json:"comparison,omitempty"`
}
type AnalyticsPoint struct {
	Date       string `json:"date"`
	Value      int64  `json:"value"`
	Cumulative *int64 `json:"cumulative,omitempty"`
}
type AnalyticsSegment struct {
	Label string `json:"label"`
	// Preserve LinkedIn's rounding and small-cohort suppression ("< 1%").
	Share string `json:"share,omitempty"`
	Count *int64 `json:"count,omitempty"`
}
type AnalyticsPost struct {
	ActivityURN string `json:"activity_urn"`
	URL         string `json:"url"`
	Value       int64  `json:"value"`
}
type AnalyticsReport struct {
	PostURN     string `json:"post_urn,omitempty"`
	customRange bool
	Interval    string                        `json:"interval,omitempty"`
	View        string                        `json:"view"`
	StartDate   string                        `json:"start_date,omitempty"`
	EndDate     string                        `json:"end_date,omitempty"`
	Metrics     map[string]AnalyticsMetric    `json:"metrics,omitempty"`
	Series      map[string][]AnalyticsPoint   `json:"series,omitempty"`
	Breakdowns  map[string][]AnalyticsSegment `json:"breakdowns,omitempty"`
	Highlights  map[string]string             `json:"highlights,omitempty"`
	RankedBy    string                        `json:"ranked_by,omitempty"`
	TopPosts    *[]AnalyticsPost              `json:"top_posts,omitempty"`
	Unavailable []string                      `json:"unavailable,omitempty"`
}
type ProfileViewer struct {
	Name       string `json:"name"`
	ProfileURL string `json:"profile_url"`
	Headline   string `json:"headline,omitempty"`
	Viewed     string `json:"viewed"`
}
type ProfileViewerPage struct {
	Days    int             `json:"days"`
	Viewers []ProfileViewer `json:"viewers"`
}

func newReport(view string) *AnalyticsReport {
	return &AnalyticsReport{View: view, Metrics: map[string]AnalyticsMetric{}, Series: map[string][]AnalyticsPoint{}, Breakdowns: map[string][]AnalyticsSegment{}}
}

// MemberAnalytics reads only the verified member's reporting surfaces.
// The daily profile series can include repeat viewers across days. Never
// substitute its sum for the distinct count LinkedIn reports for the window.
func (c *Client) MemberAnalytics(ctx context.Context, sender string, q AnalyticsQuery) (*AnalyticsReport, error) {
	if err := c.activitySender(sender); err != nil {
		return nil, err
	}
	start, end, period, err := q.window(time.Now())
	if err != nil {
		return nil, err
	}
	report := newReport(q.View)
	var path string
	switch q.View {
	case "post":
		report.PostURN = q.PostURN
		path = "/analytics/post-summary/" + q.PostURN + "/"
	case "overview":
		path = creatorPage
	case "search_appearances":
		path = appearancesPage
	case "profile_views":
		days := int(end.Sub(start)/(24*time.Hour)) + 1
		b, e := c.analyticsCard(ctx, q.View, days, start, end, period)
		if e != nil {
			return nil, e
		}
		if !report.profile(b, days) {
			return nil, ErrParseFailed
		}
		return report, nil
	case "top_posts":
		report.customRange = period == "custom"
		report.RankedBy = q.Metric
		if report.RankedBy == "" {
			report.RankedBy = "impressions"
		}
		path = postsPath(period, strings.ToUpper(report.RankedBy), start, end)
	case "content", "audience":
		args := url.Values{"timeRange": {period}}
		if period == "custom" {
			args.Set("startDate", q.StartDate)
			args.Set("endDate", q.EndDate)
		}
		path = creatorAnalytics + q.View + "/?" + args.Encode()
	default:
		return nil, ErrInvalidParams
	}
	if period != "" {
		report.StartDate = start.Format(time.DateOnly)
		report.EndDate = end.Format(time.DateOnly)
	}
	b, err := c.analyticsPage(ctx, path)
	if err != nil {
		return nil, err
	}
	switch q.View {
	case "post":
		if !report.postSummary(b) {
			return nil, ErrParseFailed
		}
	case "overview":
		if !report.overview(b) {
			return nil, ErrParseFailed
		}
	case "search_appearances", "top_posts":
		if !report.classic(b) {
			return nil, ErrParseFailed
		}
	default:
		if !report.creator(b, start, end) {
			return nil, ErrParseFailed
		}
		extra, e := c.analyticsCard(ctx, q.View, 0, start, end, period)
		if e != nil {
			return nil, e
		}
		if !report.details(extra) {
			return nil, ErrParseFailed
		}
	}
	return report, nil
}

// RecentProfileViewers returns only visible, named viewers on the initial
// result page. Never enrich anonymous entries or look up a hidden profile.
func (c *Client) RecentProfileViewers(ctx context.Context, sender string, days int) (*ProfileViewerPage, error) {
	if err := c.activitySender(sender); err != nil {
		return nil, err
	}
	q := AnalyticsQuery{View: "viewers", Days: days}
	start, end, period, err := q.window(time.Now())
	if err != nil {
		return nil, err
	}
	if days == 0 {
		days = 7
	}
	b, err := c.analyticsCard(ctx, q.View, days, start, end, period)
	if err != nil {
		return nil, err
	}
	return visibleViewers(b, days)
}
