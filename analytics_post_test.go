package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

const onePost = `<main><a href="https://www.linkedin.com/feed/update/urn:li:activity:123/">Post</a>
<p>Discovery</p><p>3,225</p><p>Impressions</p>
<div><span>In-network (followers and connections)</span><span>16%</span><span>Out-of-network</span><span>84%</span></div>
<span>2,147</span> Members reached
<p>Profile activity</p><p>12</p><p>Profile viewers from this post</p><p>0</p><p>Followers gained from this post</p>
<p>Engagement</p><p>15</p><p>Social engagements</p>
<a>Reactions <span>9</span></a><a>Comments <span>6</span></a>
<p>Reposts</p><p>0</p><p>Saves</p><p>0</p><p>Sends on LinkedIn</p><p>0</p>
<p>Premium</p><a href="/in/private/">Private Viewer</a><p>Top demographics</p>
<p>Seniority</p><p>Senior</p><p>32%</p><p>Job title</p><p>Developer</p><p>7%</p></main>`

func TestPostSummary(t *testing.T) {
	ctx := context.Background()
	q := AnalyticsQuery{View: "post", PostURN: "urn:li:activity:123"}
	calls := 0
	c := offlineClient(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/analytics/post-summary/urn:li:activity:123/" || r.Method != "GET" || r.URL.RawQuery != "" {
			t.Fatal("unexpected request")
		}
		return response(r, 200, onePost), nil
	})
	if _, e := c.MemberAnalytics(ctx, fixtureSender, q); !errors.Is(e, ErrSenderIdentityMismatch) {
		t.Fatal(e)
	}
	c.verifiedMember.Store(fixtureSender)
	for _, bad := range []AnalyticsQuery{{View: "post"}, {View: "post", PostURN: "urn:li:share:123"}, {View: "post", PostURN: "urn:li:activity:123?x=1"}, {View: "post", PostURN: q.PostURN, Days: 7}, {View: "content", PostURN: q.PostURN}} {
		if _, e := c.MemberAnalytics(ctx, fixtureSender, bad); !errors.Is(e, ErrInvalidParams) {
			t.Fatal(e)
		}
	}
	r, e := c.MemberAnalytics(ctx, fixtureSender, q)
	if e != nil || calls != 1 || r.PostURN != q.PostURN || len(r.Metrics) != 10 || r.Metrics["members_reached"].Value != 2147 || r.Metrics["impressions"].Value != 3225 || r.Metrics["comments"].Value != 6 || len(r.Breakdowns["network"]) != 2 || len(r.Breakdowns["job_title"]) != 1 {
		t.Fatal("invalid post report", e)
	}
	buf, _ := json.Marshal(r)
	if strings.Contains(string(buf), "Private Viewer") {
		t.Fatal("viewer leak")
	}
	for _, bad := range []string{strings.Replace(onePost, "123", "321", 1), strings.Replace(onePost, "3,225", "unavailable", 1), strings.Replace(onePost, "<p>15", "<p>15</p><p>Social engagements</p><p>15", 1), "<main>sign in</main>"} {
		if r := (&AnalyticsReport{PostURN: q.PostURN, Metrics: map[string]AnalyticsMetric{}, Breakdowns: map[string][]AnalyticsSegment{}}); r.postSummary([]byte(bad)) {
			t.Fatal("accepted wrong report")
		}
	}
}
func TestTopPostsCustomDateLabel(t *testing.T) {
	for _, x := range []struct {
		start, end, label string
		accept            bool
	}{
		{"2026-12-06", "2026-12-18", "December 6 - 18", true},
		{"2026-12-06", "2026-12-18", "December 6 - December 18", true},
		{"2026-12-06", "2026-12-18", "December 6 - 17", false},
		{"2026-12-06", "2026-12-18", "Past 13 days", false},
		{"2026-11-06", "2026-12-18", "November 6 - 18", false},
		{"2026-11-06", "2026-12-18", "November 6 - December 18", true},
	} {
		r := newReport("top_posts")
		r.RankedBy = "engagements"
		r.StartDate = x.start
		r.EndDate = x.end
		r.customRange = true
		raw := `<code>{"data":{"data":{"premiumDashLibraViewByTargetEntity":{"elements":[{"filter":[{"filterGroup":{"title":{"text":"Date range"},"text":{"text":"LABEL"}}},{"filterGroup":{"title":{"text":"Metric type"},"text":{"text":"Engagements"}}}],"*card":["c"]}]}}},"included":[{"entityUrn":"c","components":[{"leiaComponent":{"analyticsObjectList":{"items":[]}}}]}]}</code>`
		if r.classic([]byte(strings.Replace(raw, "LABEL", x.label, 1))) != x.accept {
			t.Error(x.label)
		}
	}
}
