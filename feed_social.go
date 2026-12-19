package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"strings"
)

type FeedComment struct {
	URN, Text, Reaction, ParentURN string
	Own                            bool
}

func feedCommentID(p *FeedPost, urn string) (string, error) {
	s, err := CanonicalCommentURN(urn)
	if err != nil {
		return "", err
	}
	post, _ := CommentPostURN(s)
	if post != p.ActivityURN && post != p.URN {
		return "", ErrInvalidParams
	}
	return strings.TrimSuffix(strings.Split(s, ",")[1], ")"), nil
}

func (c *Client) ReadFeedComment(ctx context.Context, sender, post, comment string) (*FeedComment, error) {
	p, e := c.ReadFeedPost(ctx, sender, post)
	if e != nil {
		return nil, e
	}
	return c.readFeedComment(ctx, sender, p, comment)
}
func (c *Client) readFeedComment(ctx context.Context, sender string, p *FeedPost, comment string) (*FeedComment, error) {
	id, err := feedCommentID(p, comment)
	if err != nil {
		return nil, err
	}
	short := "urn:li:comment:(" + strings.TrimPrefix(p.ActivityURN, "urn:li:") + "," + id + ")"
	b, err := c.makeRequest(ctx, apiBase+"/feed/comments?q=singleComment&commentUrn="+url.QueryEscape(short))
	if err != nil {
		return nil, err
	}
	canonical, _ := CanonicalCommentURN(comment)
	if err := verifyExactParentComment(b, canonical, &CommentTarget{ActivityURN: p.ActivityURN, PostURN: p.URN}); err != nil {
		return nil, err
	}
	var obj struct {
		Data struct {
			Refs []string `json:"*elements"`
		} `json:"data"`
		Included []map[string]any `json:"included"`
	}
	if json.Unmarshal(b, &obj) != nil || len(obj.Data.Refs) != 1 {
		return nil, ErrParseFailed
	}
	for _, raw := range obj.Included {
		if raw["entityUrn"] != obj.Data.Refs[0] {
			continue
		}
		text, _ := raw["commentV2"].(map[string]any)
		actor, _ := raw["commenter"].(map[string]any)
		if actor == nil {
			actor, _ = raw["actor"].(map[string]any)
		}
		owner := feedActor(actor, sender)
		if ref, ok := raw["*commenter"].(string); ok {
			who, e := CanonicalMemberURN(ref)
			owner = (actor == nil || owner) && e == nil && who == sender
		}
		result := &FeedComment{URN: canonical, Text: firstString(text, "text"), Own: owner, Reaction: observedReaction(raw)}
		if s := firstString(raw, "parentCommentUrn", "dashParentCommentUrn"); s != "" {
			parent, err := CanonicalCommentURN(s)
			if err != nil {
				return nil, ErrParseFailed
			}
			result.ParentURN = parent
		}
		for _, counts := range obj.Included {
			if counts["entityUrn"] != nil && counts["entityUrn"] == raw["*socialDetail"] {
				result.Reaction = observedReaction(counts)
			}
		}
		return result, nil
	}
	return nil, ErrNotFound
}

// SetFeedReaction requests a desired state. Removal uses the observed reaction.
// A reaction count or an unrecognized reaction cannot authorize a toggle.
func (c *Client) SetFeedReaction(ctx context.Context, sender, post, comment, desired string) (bool, error) {
	if desired != "none" && feedReactions[desired] == "" {
		return false, ErrInvalidParams
	}
	p, err := c.ReadFeedPost(ctx, sender, post)
	if err != nil {
		return false, err
	}
	current := p.Reaction
	source := "Update"
	thread := map[string]any{"threadUrnActivityThreadUrn": map[string]any{"activityUrn": map[string]string{"activityId": strings.TrimPrefix(p.ActivityURN, "urn:li:activity:")}}}
	if comment != "" {
		item, err := c.readFeedComment(ctx, sender, p, comment)
		if err != nil {
			return false, err
		}
		current = item.Reaction
		source = "Comment"
		id, _ := feedCommentID(p, comment)
		thread = map[string]any{"threadUrnCommentThreadUrn": map[string]any{"commentUrn": map[string]string{"commentId": id, "thread": p.ActivityURN}}}
	}
	if current == "" {
		return false, ErrParseFailed
	}
	if current == desired {
		return false, nil
	}
	operation, kind := "create", desired
	if desired == "none" {
		operation, kind = "delete", current
	}
	request := "com.linkedin.sdui.reactions." + operation
	payload := map[string]any{"threadUrn": thread, "reactionSource": source, "reactionType": "ReactionType_" + feedReactions[kind]}
	args := map[string]any{"$type": sduiRequestedArguments, "requestedStateKeys": []any{}, "payload": payload, "requestMetadata": map[string]string{"$type": sduiRequestMetadata}}
	ui := maps.Clone(args)
	ui["states"], ui["screenId"], ui["knownTemplateIds"] = []any{}, "com.linkedin.sdui.flagshipnav.feed.UpdateDetail", []any{}
	b, _ := json.Marshal(map[string]any{"requestId": request, "states": []any{}, "requestedArguments": ui, "serverRequest": map[string]any{"requestId": request, "requestedArguments": args, "isStreaming": false, "isApfcEnabled": false, "rumPageKey": ""}})
	endpoint := baseURL + "/flagship-web/rsc-action/actions/server-request?sduiid=" + request + "&parentSpanId=" + url.QueryEscape(randomBase64(8))
	raw, _, e := c.makeWriteRequestAs(ctx, endpoint, b, nil, func(h map[string]string) {
		c.applySDUIHeaders(h, "d_flagship3_detail_base", randomBase64(16))
		h["Referer"] = baseURL + "/feed/update/" + p.ActivityURN + "/"
	})
	if e != nil {
		return false, e
	}
	if err := serverRequestOutcome(raw, writeUnknownFeedReceipt); err != nil {
		return false, err
	}
	return true, nil
}

// Comment mutations always resolve the parent activity and verify the current
// author and text before addressing the single comment resource.
func (c *Client) checkedComment(ctx context.Context, sender, post, comment, before string) (string, error) {
	if before == "" {
		return "", ErrInvalidParams
	}
	p, err := c.ReadFeedPost(ctx, sender, post)
	if err != nil {
		return "", err
	}
	item, err := c.readFeedComment(ctx, sender, p, comment)
	if err != nil {
		return "", err
	}
	if !item.Own || item.Text != before {
		return "", ErrFeedConflict
	}
	id, _ := feedCommentID(p, comment)
	native := "urn:li:fsd_comment:(" + id + "," + p.ActivityURN + ")"
	return apiBase + "/voyagerSocialDashNormComments/" + url.QueryEscape(native), nil
}

func (c *Client) EditFeedComment(ctx context.Context, sender, post, comment, before, text string) error {
	if validateOutreachText(text, CommentLimit) != nil || strings.ContainsRune(text, 0) {
		return ErrInvalidParams
	}
	resource, err := c.checkedComment(ctx, sender, post, comment, before)
	if err != nil {
		return err
	}
	value := map[string]any{"text": text, "attributesV2": []any{}, "$type": "com.linkedin.voyager.dash.common.text.TextViewModel"}
	_, _, err = c.editResource(ctx, resource, map[string]any{"commentary": value})
	if err != nil && !errors.Is(err, ErrWriteUnknown) {
		return err
	}
	read, err := c.ReadFeedComment(ctx, sender, post, comment)
	if err != nil || !read.Own || read.Text != text {
		return unknownReceiptReason(writeUnknownFeedReceipt)
	}
	return nil
}
func (c *Client) DeleteFeedComment(ctx context.Context, sender, post, comment, before string) error {
	resource, err := c.checkedComment(ctx, sender, post, comment, before)
	if err != nil {
		return err
	}
	if err = c.removeResource(ctx, resource); err != nil && !errors.Is(err, ErrWriteUnknown) {
		return err
	}
	p, err := c.ReadFeedPost(ctx, sender, post)
	if err != nil {
		return unknownReceiptReason(writeUnknownFeedReceipt)
	}
	_, err = c.readFeedComment(ctx, sender, p, comment)
	if !errors.Is(err, ErrNotFound) {
		return unknownReceiptReason(writeUnknownFeedReceipt)
	}
	return nil
}

// Some creation responses carry a *singleComment collection reference and
// a separate Rest.li identity. Accept neither in isolation. Read the selected
// comment back to prove the author, text and exact parent before resolving it.
func (c *Client) confirmCommentReference(ctx context.Context, body []byte, restID, location string, t *CommentTarget, text, sender string) (string, bool) {
	var root map[string]any
	if restID == "" || json.Unmarshal(body, &root) != nil || hasErrorEnvelope(root) {
		return "", false
	}
	data, _ := root["data"].(map[string]any)
	if data["$type"] != "com.linkedin.voyager.dash.social.NormComment" || hasErrorEnvelope(data) || firstString(data, "*singleComment") == "" {
		return "", false
	}
	for k := range root {
		if k != "data" && k != "included" {
			return "", false
		}
	}
	for k := range data {
		switch k {
		case "$type", "$recipeTypes", "entityUrn", "*singleComment":
		default:
			return "", false
		}
	}
	id, e := commentURNHeader(restID)
	if e != nil {
		return "", false
	}
	primary, e := commentCreationURN(firstString(data, "entityUrn"))
	if e != nil || !sameComment(id, primary, t) {
		return "", false
	}
	if location != "" {
		alias, e := commentLocation(location, t)
		if e != nil || !sameComment(alias, id, t) {
			return "", false
		}
	}
	if t.ParentCommentURN != "" && sameComment(id, t.ParentCommentURN, t) {
		return "", false
	}
	post := &FeedPost{URN: t.PostURN, ActivityURN: t.ActivityURN}
	item, e := c.readFeedComment(ctx, sender, post, id)
	if e != nil || !item.Own || item.Text != text || !sameComment(item.ParentURN, t.ParentCommentURN, t) {
		return "", false
	}
	return id, true
}
