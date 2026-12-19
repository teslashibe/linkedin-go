package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAnalyticsGateAndWindows(t *testing.T) {
	calls := 0
	c := offlineClient(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(r, 200, "<html>Login</html>"), nil
	})
	ctx := context.Background()
	if _, e := c.MemberAnalytics(ctx, fixtureSender, AnalyticsQuery{View: "overview"}); !errors.Is(e, ErrSenderIdentityMismatch) {
		t.Fatal(e)
	}
	c.verifiedMember.Store(fixtureSender)
	for _, q := range []AnalyticsQuery{{View: "viewers"}, {View: "profile_views", Days: 30}, {View: "overview", Days: 7}, {View: "content", Metric: "reach"}, {View: "top_posts", Metric: "url"}, {View: "content", StartDate: "2026-01-02"}, {View: "content", StartDate: "2026-01-02", EndDate: "2026-01-01"}, {View: "//other"}} {
		if _, e := c.MemberAnalytics(ctx, fixtureSender, q); !errors.Is(e, ErrInvalidParams) {
			t.Fatal(q, e)
		}
	}
	if calls != 0 {
		t.Fatal(calls)
	}
	if _, e := c.MemberAnalytics(ctx, fixtureSender, AnalyticsQuery{View: "overview"}); !errors.Is(e, ErrParseFailed) || calls != 1 {
		t.Fatal(calls, e)
	}
	a, z, period, e := (AnalyticsQuery{View: "audience", StartDate: "2026-02-27", EndDate: "2026-03-01"}).window(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	if e != nil || period != "custom" || z.Sub(a) != 48*time.Hour {
		t.Fatal(e)
	}
}

func TestAnalyticsDailyAndCumulative(t *testing.T) {
	const sample = `"series":[{"name":"New followers","data":[{"x":0,"y":4},{"x":86400000,"y":3}]}],"series":[{"name":"New followers","data":[{"x":0,"y":4},{"x":86400000,"y":-1}]}]`
	start, end := time.UnixMilli(0).UTC(), time.UnixMilli(86400000).UTC()
	for _, s := range []string{sample, strings.Replace(sample, "-1", "null", 1), strings.Replace(sample, "-1", "-2", 1), strings.Replace(sample, "86400000", "0", 1)} {
		html := `<main><p>Follower growth</p><p>1,200</p><p>Total followers</p></main><script>window.__como_rehydration__.push('` + s + `')</script>`
		r := newReport("audience")
		ok := r.creator([]byte(html), start, end)
		if ok != (s == sample) {
			t.Fatal(s)
		}
		if ok && (r.Metrics["total_followers"].Value != 1200 || r.Series["new_followers"][1].Value != -1 || *r.Series["new_followers"][1].Cumulative != 3) {
			t.Fatal(r)
		}
	}
}

func TestAnalyticsDashboard(t *testing.T) {
	b := `<main><a href="/analytics/creator/audience/"><p>Total followers</p><p>321</p><p>0%</p></a>
 <a href="/analytics/profile-views/?dateRanges=7"><p>Profile viewers</p><p>3</p><p>15%</p></a>
 <a href="/analytics/search-appearances/"><p>Search appearances Jan 2–8</p><p>vs. Dec 26–Jan 1</p><p>10</p><p>0%</p></a>
 <a href="/analytics/creator/content/"><p>Post impressions</p><p>120</p></a></main>
 <script>window.__como_rehydration__.push('{"children":"$L1"},{"children":["15%"]}1:["$","$L2",null,{"display":"block","imageId":12,"color":"negative"}]')</script>`
	r := newReport("overview")
	if !r.overview([]byte(b)) || r.Metrics["search_appearances"].Period != "Jan 2–8" || r.Metrics["impressions"].ChangePercent != nil {
		t.Fatal(r)
	}
	change := r.Metrics["profile_viewers"].ChangePercent
	if change == nil || *change != -15 {
		t.Fatal(change)
	}
}

func cardFixture(key, content string) string {
	return fmt.Sprintf(`0:{"response":{"$type":"%s","errors":[],"completionAction":{"actions":[{"value":{"key":{"value":{"id":"%s"}},"content":{"newComponent":%s}}}]}}}`, sduiServerRequestResponse, key, content)
}

func TestAnalyticsNamedViewerIsolation(t *testing.T) {
	root := cardFixture("WvmpEntityList", `["$","div",null,{"viewTrackingSpecs":{"viewName":"viewer-list"},"children":["$L1","$L2","$L3"]}]`)
	person := `["$","div",null,{"viewTrackingSpecs":{"viewName":"viewer-list-item","semanticPosition":{"verticalPosition":1}},"url":"/in/example/","requestedArguments":{"payload":{"isVanityNameResolved":true,"vanityName":"example"}},"children":["Sample User","Sample User","• 2nd","Product","Viewed 2d ago"]}]`
	raw := root + "\n1:" + person + "\n2:" + strings.ReplaceAll(person, "Sample User", "LinkedIn Member") + "\n3:" + strings.ReplaceAll(person, "example", "../secret") + "\n4:" + strings.ReplaceAll(person, "example", "unlinked")
	page, e := visibleViewers([]byte(raw), 7)
	if e != nil || len(page.Viewers) != 1 || page.Viewers[0].ProfileURL != baseURL+"/in/example/" {
		t.Fatal(page, e)
	}
	if _, e = visibleViewers([]byte(strings.Replace(raw, "viewer-list", "other", 1)), 7); !errors.Is(e, ErrParseFailed) {
		t.Fatal(e)
	}
}

func TestAnalyticsProfileDistinctAndSmallCohorts(t *testing.T) {
	now := time.Date(2026, 4, 14, 0, 0, 0, 0, time.UTC)
	data := []chartDatum{}
	for i := range 7 {
		v := int64(1)
		data = append(data, chartDatum{X: now.AddDate(0, 0, i).UnixMilli(), Y: &v})
	}
	raw, _ := json.Marshal(data)
	body := cardFixture("stats", `["$","div",null,{"children":["4","Profile viewers"],"series":[{"name":"Viewers","data":`+string(raw)+`}]}]`)
	r := newReport("profile_views")
	if !r.profile([]byte(body), 7) || r.Metrics["profile_viewers"].Value != 4 || len(r.Series["profile_viewers"]) != 7 {
		t.Fatal(r)
	}
	if r.profile([]byte(body), 14) {
		t.Fatal("wrong period")
	}
	detail := cardFixture("demo", `{"navLinksProps":{"items":[{"navItemProps":{"text":"Industry"},"key":{"value":{"id":"AA_TOP_DEMOGRAPHICSpercentageComparisonModuleComponentRef"}},"content":{"newComponent":["Software","< 1%"]}}]}}`)
	r = newReport("audience")
	if !r.details([]byte(detail)) || len(r.Breakdowns["industry"]) != 1 || r.Breakdowns["industry"][0].Share != "< 1%" {
		t.Fatal(r)
	}
	if r.details([]byte(strings.Replace(detail, `"errors":[]`, `"errors":[{}]`, 1))) {
		t.Fatal("accepted provider error")
	}
}

func TestAnalyticsRedirectAndLimit(t *testing.T) {
	for _, status := range []int{302, 429} {
		calls := 0
		c := offlineClient(func(req *http.Request) (*http.Response, error) {
			calls++
			r := response(req, status, "")
			r.Header.Set("Location", "https://outside.invalid/login")
			return r, nil
		})
		c.verifiedMember.Store(fixtureSender)
		if _, e := c.MemberAnalytics(context.Background(), fixtureSender, AnalyticsQuery{View: "overview"}); e == nil || calls != 1 {
			t.Fatal(status, e, calls)
		}
	}
}

func TestAnalyticsProfileIntervals(t *testing.T) {
	end := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		days, step int
		interval   string
	}{{7, 1, "day"}, {14, 7, "week"}, {28, 7, "week"}, {90, 7, "week"}, {365, 7, "week"}, {14, 1, "day"}} {
		var data []chartDatum
		for i := (tc.days - 1) / tc.step; i >= 0; i-- {
			value := int64(i + 1)
			data = append(data, chartDatum{X: end.AddDate(0, 0, -tc.step*i).UnixMilli(), Y: &value})
		}
		parse := func() (*AnalyticsReport, bool) {
			raw, _ := json.Marshal(data)
			body := cardFixture("stats", `["$","div",null,{"children":["5","Profile viewers"],"series":[{"name":"Viewers","data":`+string(raw)+`}]}]`)
			r := newReport("profile_views")
			return r, r.profile([]byte(body), tc.days)
		}
		if r, ok := parse(); !ok || r.Interval != tc.interval || r.StartDate != end.AddDate(0, 0, 1-tc.days).Format(time.DateOnly) || len(r.Series["profile_viewers"]) != len(data) {
			t.Fatal(tc, r)
		}
		data[0].X += 24 * 60 * 60 * 1000
		if _, ok := parse(); ok {
			t.Fatalf("accepted shifted bucket for %d days", tc.days)
		}
	}
}
