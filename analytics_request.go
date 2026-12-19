package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	creatorPage      = "/creator/grow/performance/"
	creatorAnalytics = "/analytics/creator/"
	viewsPage        = "/analytics/profile-views/"
	appearancesPage  = "/analytics/search-appearances/"
)

// Analytics uses signed web pages. The JSON client treats HTML as a login
// failure. Keep these reads bounded, same-origin and subject to the same gate.
func (c *Client) analyticsPage(ctx context.Context, path string) ([]byte, error) {
	if err := c.checkCooldown(); err != nil {
		return nil, err
	}
	release := c.acquireRequestSlot(ctx)
	if release == nil {
		return nil, ctx.Err()
	}
	defer release()
	target := baseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, ErrInvalidParams
	}
	h := map[string]string{}
	c.applyVoyagerHeaders(h, target, false)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept", "text/html")
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if err := c.gateBeforeRequest(ctx); err != nil {
		return nil, err
	}
	started := time.Now()
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrRequestFailed
	}
	defer res.Body.Close()
	c.absorbSetCookies(res)
	c.observeResponse(http.MethodGet, res)
	if res.StatusCode == 429 {
		return nil, c.rateLimitFailureAt(res, started)
	}
	if res.StatusCode != 200 {
		if err := c.classifyResponse(res, baseURL); err != nil {
			return nil, err
		}
		return nil, ErrParseFailed
	}
	b, err := readResponseBodyLimit(res, 8<<20)
	if err != nil {
		return nil, err
	}
	if err := detectRestrictionInBody(b); err != nil {
		return nil, err
	}
	return b, nil
}

// analyticsCard only constructs the four read requests backing these reports.
// No action, template, key or target URL is accepted from a caller.
func (c *Client) analyticsCard(ctx context.Context, view string, days int, start, end time.Time, period string) ([]byte, error) {
	var id, screen, key, path string
	states, keys := []any{}, []any{}
	payload := map[string]any{}
	bind := func(field, name, kind string, v any) {
		ref := map[string]string{"$case": "id", "id": name}
		keys = append(keys, map[string]any{"key": map[string]any{"value": ref}})
		states = append(states, map[string]any{"key": name, "namespace": "MemoryNamespace", "value": v, "originalProtoCase": kind, "protoKey": map[string]any{"$type": "proto.sdui.Key", "value": ref}})
		payload[field] = map[string]string{"key": name, "namespace": "MemoryNamespace"}
	}
	switch view {
	case "audience", "content":
		path = creatorAnalytics + view + "/"
		key = "d_flagship3_leia_creator_analytics_" + view
		id = "com.linkedin.sdui.requests.creatoranalytics."
		screen = "creatoranalytics."
		for _, item := range []struct {
			name string
			t    time.Time
		}{{"start", start}, {"end", end}} {
			bind(item.name+"Date", view+"_analytics_state_"+item.name+"_date_binding", "dateValue", map[string]any{"$type": "proto.sdui.common.Date", "day": item.t.Day(), "month": item.t.Month(), "year": item.t.Year()})
		}
		if view == "audience" {
			id += "aaSlowMetrics"
			screen += "AudienceAnalytics"
		} else {
			id += "caSlowMetrics"
			screen += "ContentAnalytics"
			bind("topPostLeafPageUrl", "topPostLeafPageUrl", "stringValue", baseURL+postsPath(period, "IMPRESSIONS", start, end))
		}
	case "profile_views", "viewers":
		path, key, screen = viewsPage, "d_flagship3_leia_wvmp", "premium.wvmp.WVMP"
		filter := "WvmpSearchFilterType_DATE_RANGE"
		id = "WvmpAnalytics"
		prefix := "analyticsFieldsFilterPrefix"
		payload["filterTypeList"] = []string{filter}
		if view == "viewers" {
			id, prefix = "WvmpEntityList", "entityListQueryFilterPrefix"
			payload["sortType"] = "ProfileViewSortType_TIME_DESCENDING"
			payload["requestNextBestActions"] = true
		} else {
			payload["highlightCardDimensions"] = []string{"DimensionType_LOCATION", "DimensionType_INDUSTRY", "DimensionType_ORGANIZATION"}
			payload["detailsCardDimensions"] = []string{"DimensionType_ORGANIZATION"}
			payload["highlightCardResultCount"], payload["detailsCardResultCount"] = 4, 23
		}
		bind("dateRangeSelectionFilters", prefix+filter, "stringListValue", []string{"WvmpSearchFilterTimeRange_LAST_" + strconv.Itoa(days) + "_DAYS"})
	default:
		return nil, ErrInvalidParams
	}
	args := map[string]any{"$type": sduiRequestedArguments, "requestedStateKeys": keys, "payload": payload, "requestMetadata": map[string]string{"$type": sduiRequestMetadata}}
	ui := maps.Clone(args)
	ui["states"], ui["screenId"], ui["knownTemplateIds"] = states, "com.linkedin.sdui.flagshipnav."+screen, []any{}
	b, _ := json.Marshal(map[string]any{"requestId": id, "states": states, "requestedArguments": ui, "serverRequest": map[string]any{"requestId": id, "requestedArguments": args}})
	endpoint := baseURL + "/flagship-web/rsc-action/actions/server-request?sduiid=" + id + "&parentSpanId=" + url.QueryEscape(randomBase64(8))
	raw, _, err := c.makeWriteRequestAs(ctx, endpoint, b, nil, func(h map[string]string) { c.applySDUIHeaders(h, key, randomBase64(16)); h["Referer"] = baseURL + path })
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var w *WriteError
		if errors.As(err, &w) {
			if w.Cause == nil || errors.Is(err, ErrWriteUnknown) || errors.Is(err, ErrWriteRejected) {
				return nil, ErrRequestFailed
			}
			return nil, w.Cause
		}
		return nil, err
	}
	return raw, nil
}

func postsPath(period, metric string, start, end time.Time) string {
	return creatorAnalytics + "top-posts/?" + url.Values{"timeRange": {period}, "metricType": {metric}, "startDate": {start.Format(time.DateOnly)}, "endDate": {end.Format(time.DateOnly)}}.Encode()
}
