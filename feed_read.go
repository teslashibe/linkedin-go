package linkedin

import (
	"context"
	"encoding/json"
	"net/url"
)

const feedDetail = apiBase + "/feed/updatesV2?q=backendUrnOrNss&urnOrNss="

func (c *Client) ReadFeedPost(ctx context.Context, sender, urn string) (*FeedPost, error) {
	if _, err := canonicalPostReference(urn); err != nil {
		return nil, err
	}
	if err := c.feedSender(ctx, sender); err != nil {
		return nil, err
	}
	body, err := c.makeRequest(ctx, feedDetail+url.QueryEscape(urn))
	if err != nil {
		return nil, err
	}
	return parseFeedDetail(body, sender, urn)
}

func feedActor(actor map[string]any, sender string) bool {
	if sender == "" || hasErrorEnvelope(actor) {
		return false
	}
	// Only the author's own mini profile references count. Ignore mentions,
	// reshares and other profiles nested in the response.
	nodes := []map[string]any{actor}
	for _, name := range []string{"image", "name"} {
		data, _ := actor[name].(map[string]any)
		attrs, _ := data["attributes"].([]any)
		for _, raw := range attrs {
			node, _ := raw.(map[string]any)
			nodes = append(nodes, node)
		}
	}
	matched := false
	for _, node := range nodes {
		if ref, present := node["*miniProfile"]; present {
			raw, ok := ref.(string)
			m, err := CanonicalMemberURN(raw)
			if !ok || err != nil || m != sender {
				return false
			}
			matched = true
		}
	}
	return matched
}
func parseFeedDetail(body []byte, sender, want string) (*FeedPost, error) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil || hasErrorEnvelope(root) {
		return nil, ErrParseFailed
	}
	data, _ := root["data"].(map[string]any)
	refs, ok := data["*elements"].([]any)
	if !ok || hasErrorEnvelope(data) {
		return nil, ErrParseFailed
	}
	if len(refs) == 0 {
		return nil, ErrNotFound
	}
	if len(refs) != 1 {
		return nil, ErrParseFailed
	}
	ref, ok := refs[0].(string)
	if !ok || ref == "" {
		return nil, ErrParseFailed
	}
	included, _ := root["included"].([]any)
	objects := map[string]map[string]any{}
	for _, raw := range included {
		obj, _ := raw.(map[string]any)
		if id := firstString(obj, "entityUrn"); id != "" {
			if _, exists := objects[id]; exists {
				return nil, ErrParseFailed
			}
			objects[id] = obj
		}
	}
	update := objects[ref]
	meta, _ := update["updateMetadata"].(map[string]any)
	// A removed share can still have a 200 envelope. Accept only the
	// exact requested share's empty placeholder. A missing actor by itself
	// cannot distinguish a removed post from a changed response format.
	if validShare(want) && ref == "urn:li:fs_updateV2:("+want+",FEED_DETAIL,EMPTY,DEFAULT,false)" &&
		meta["urn"] == want && meta["shareUrn"] == nil && update["actor"] == nil && update["commentary"] == nil && !hasErrorEnvelope(update) && !hasErrorEnvelope(meta) {
		content, _ := update["content"].(map[string]any)
		title, _ := content["title"].(map[string]any)
		if content["$type"] == "com.linkedin.voyager.feed.render.EntityComponent" && title["text"] == "This post cannot be displayed" {
			return nil, ErrNotFound
		}
	}
	share, activity := firstString(meta, "shareUrn"), firstString(meta, "urn")
	if hasErrorEnvelope(update) || hasErrorEnvelope(meta) || !validShare(share) || activity == "" || embeddedActivityURN(ref) != activity || want != activity && want != share {
		return nil, ErrParseFailed
	}
	a, _ := update["actor"].(map[string]any)
	commentary, _ := update["commentary"].(map[string]any)
	text, _ := commentary["text"].(map[string]any)
	p := &FeedPost{URN: share, ActivityURN: activity, Own: feedActor(a, sender), Text: firstString(text, "text")}
	switch meta["shareAudience"] {
	case "PUBLIC":
		p.Audience = "anyone"
	case "CONNECTIONS", "CONNECTIONS_ONLY":
		p.Audience = "connections"
	}
	social := objects[firstString(update, "*socialDetail")]
	if social["urn"] == activity {
		for k, v := range feedComments {
			if social["allowedCommentersScope"] == v {
				p.Comments = k
			}
		}
		counts := objects[firstString(social, "*totalSocialActivityCounts")]
		if counts["urn"] == activity {
			p.Reaction = observedReaction(counts)
		}
	}
	content, _ := update["content"].(map[string]any)
	if images, ok := content["images"].([]any); ok {
		p.Images = len(images)
	}
	return p, nil
}
func observedReaction(obj map[string]any) string {
	if v, ok := obj["reacted"].(string); ok {
		for k, t := range feedReactions {
			if t == v {
				return k
			}
		}
		return ""
	}
	if obj["liked"] == false && obj["reacted"] == nil {
		return "none"
	}
	return ""
}

var feedReactions = map[string]string{"like": "LIKE", "support": "APPRECIATION", "celebrate": "PRAISE", "love": "EMPATHY", "insightful": "INTEREST", "funny": "ENTERTAINMENT"}
