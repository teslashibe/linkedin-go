package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"
)

const fixtureSender = "urn:li:fsd_profile:own42"
const fixturePost = "urn:li:share:120"
const fixtureDetail = `{"data":{"*elements":["urn:li:fs_updateV2:(urn:li:activity:90,FEED_DETAIL)"]},"included":[{"entityUrn":"urn:li:fs_updateV2:(urn:li:activity:90,FEED_DETAIL)","updateMetadata":{"urn":"urn:li:activity:90","shareUrn":"urn:li:share:120","shareAudience":"CONNECTIONS"},"actor":{"image":{"attributes":[{"*miniProfile":"urn:li:fs_miniProfile:own42"}]}},"commentary":{"text":{"text":"before"}},"*socialDetail":"detail"},{"entityUrn":"detail","urn":"urn:li:activity:90","allowedCommentersScope":"ALL","*totalSocialActivityCounts":"counts"},{"entityUrn":"counts","urn":"urn:li:activity:90","liked":false}]}`

func TestFeedPublishWithImage(t *testing.T) {
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 4, 5))); err != nil {
		t.Fatal(err)
	}
	n := 0
	c := offlineClient(func(r *http.Request) (*http.Response, error) {
		n++
		b, _ := io.ReadAll(r.Body)
		switch n {
		case 1:
			if !bytes.Contains(b, []byte("IMAGE_SHARING")) {
				t.Fatal("wrong image registration")
			}
			return response(r, 200, `{"data":{"value":{"urn":"urn:li:digitalmediaAsset:TEST","type":"SINGLE","singleUploadUrl":"https://www.linkedin.com/dms-uploads/asset"}}}`), nil
		case 2:
			if r.Method != "PUT" || !bytes.Equal(b, imageBytes.Bytes()) {
				t.Fatal("wrong upload")
			}
			return response(r, 201, ""), nil
		case 3:
			var x map[string]any
			json.Unmarshal(b, &x)
			if r.URL.String() != feedShares || r.Method != "POST" || x["visibleToConnectionsOnly"] != true || x["allowedCommentersScope"] != "ALL" || !bytes.Contains(b, []byte(`"altText":"blue"`)) {
				t.Fatal("draft changed")
			}
			return response(r, 201, `{"data":{"urn":"urn:li:share:120","commentary":{"text":"example"}}}`), nil
		}
		t.Fatal("request repeated")
		return nil, nil
	})
	c.verifiedMember.Store(fixtureSender)
	d := FeedDraft{Text: "example", Comments: "anyone", Audience: "connections", Images: []FeedImage{{Data: imageBytes.Bytes(), AltText: "blue"}}}
	for _, bad := range []FeedDraft{{Text: "hello", Audience: "public", Comments: "anyone"}, {Text: "hello", Audience: "anyone"}, {Text: "ok", Audience: "connections", Comments: "anyone", Images: append(d.Images, FeedImage{Data: []byte("spoof")})}} {
		if _, e := c.PublishFeedPost(context.Background(), fixtureSender, bad); !errors.Is(e, ErrInvalidParams) || n != 0 {
			t.Fatal("invalid post sent")
		}
	}
	id, err := c.PublishFeedPost(context.Background(), fixtureSender, d)
	if id != fixturePost || err != nil || n != 3 {
		t.Fatal(id, err, n)
	}
}
func TestFeedEditDeleteAndReaction(t *testing.T) {
	for _, tt := range []struct {
		op, detail, method string
		rejected           bool
	}{
		{"edit", fixtureDetail, "POST", false}, {"delete", fixtureDetail, "DELETE", false}, {"like", fixtureDetail, "POST", false}, {"none", fixtureDetail, "", false},
		{"delete", strings.ReplaceAll(fixtureDetail, "own42", "other"), "", true},
		{"edit", strings.ReplaceAll(fixtureDetail, "before", "changed"), "", true},
		{"delete", strings.ReplaceAll(fixtureDetail, "share:120", "share:22"), "", true},
		{"edit", strings.ReplaceAll(fixtureDetail, "*elements", "unbound"), "", true},
	} {
		t.Run(tt.op, func(t *testing.T) {
			count := 0
			c := offlineClient(func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					if count > 0 && tt.op == "edit" {
						return response(r, 200, strings.ReplaceAll(tt.detail, "before", "edited")), nil
					}
					if count > 0 && tt.op == "delete" {
						return response(r, 200, `{"data":{"*elements":[]}}`), nil
					}
					return response(r, 200, tt.detail), nil
				}
				count++
				if count > 1 || r.Method != tt.method {
					t.Fatal("unexpected mutation", r.Method)
				}
				if tt.op == "like" {
					b, _ := io.ReadAll(r.Body)
					if bytes.Count(b, []byte("ReactionType_LIKE")) != 2 || !bytes.Contains(b, []byte(`"activityId":"90"`)) {
						t.Fatal("wrong reaction")
					}
					return response(r, 200, `0:{"response":{"$type":"proto.sdui.responses.ServerRequestResponse","errors":[]}}`), nil
				}
				if !strings.HasSuffix(r.URL.Path, fixturePost) {
					t.Fatal("wrong resource")
				}
				if tt.op == "edit" {
					b, _ := io.ReadAll(r.Body)
					if !bytes.Contains(b, []byte(`"text":"edited"`)) {
						t.Fatal("no edit")
					}
				}
				return response(r, 204, ""), nil
			})
			c.verifiedMember.Store(fixtureSender)
			ctx := context.Background()
			var e error
			switch tt.op {
			case "edit":
				e = c.EditFeedPost(ctx, fixtureSender, fixturePost, "before", "edited")
			case "delete":
				e = c.DeleteFeedPost(ctx, fixtureSender, fixturePost, "before")
			default:
				_, e = c.SetFeedReaction(ctx, fixtureSender, fixturePost, "", tt.op)
			}
			if (e != nil) != tt.rejected || (count == 1) != (tt.method != "") {
				t.Fatal(e, count)
			}
		})
	}
}
func TestFeedUnknownCannotReplay(t *testing.T) {
	for _, raw := range []string{`{"included":[{"urn":"urn:li:share:120"}]}`, `{"data":{"urn":"urn:li:share:120","shareUrn":"urn:li:share:121"}}`, `<html>login</html>`, ""} {
		n := 0
		c := offlineClient(func(r *http.Request) (*http.Response, error) {
			n++
			if raw == "" {
				return nil, io.ErrUnexpectedEOF
			}
			return response(r, 200, raw), nil
		})
		c.verifiedMember.Store(fixtureSender)
		_, err := c.PublishFeedPost(context.Background(), fixtureSender, FeedDraft{Text: "example", Comments: "anyone", Audience: "connections"})
		if n != 1 || !errors.Is(err, ErrWriteUnknown) {
			t.Fatal(err, n)
		}
	}
}
func TestFeedDeletedPlaceholder(t *testing.T) {
	const body = `{"data":{"*elements":["urn:li:fs_updateV2:(urn:li:share:120,FEED_DETAIL,EMPTY,DEFAULT,false)"]},"included":[{"entityUrn":"urn:li:fs_updateV2:(urn:li:share:120,FEED_DETAIL,EMPTY,DEFAULT,false)","updateMetadata":{"urn":"urn:li:share:120"},"content":{"$type":"com.linkedin.voyager.feed.render.EntityComponent","title":{"text":"This post cannot be displayed"}}}]}`
	if _, e := parseFeedDetail([]byte(body), fixtureSender, fixturePost); !errors.Is(e, ErrNotFound) {
		t.Fatal(e)
	}
	for _, bad := range []string{strings.ReplaceAll(body, "share:120", "share:121"), strings.ReplaceAll(body, "cannot be displayed", "failed"), strings.Replace(body, `"content":`, `"actor":{},"content":`, 1)} {
		if _, e := parseFeedDetail([]byte(bad), fixtureSender, fixturePost); !errors.Is(e, ErrParseFailed) {
			t.Fatal(e)
		}
	}
}

const feedCommentFixture = `{"data":{"*elements":["urn:li:comment:42"]},"included":[{"$type":"com.linkedin.voyager.feed.Comment","entityUrn":"urn:li:fs_comment:opaque","urn":"urn:li:comment:(activity:90,42)","commentV2":{"text":"test comment"},"commenter":{"*miniProfile":"urn:li:fs_miniProfile:own42"}}]}`

func TestFeedCommentAfterUnknown(t *testing.T) {
	for _, mode := range []string{"edit", "unchanged", "delete", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			count := 0
			c := offlineClient(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					if strings.Contains(r.URL.Path, "updatesV2") {
						return response(r, 200, fixtureDetail), nil
					}
					raw := strings.Replace(feedCommentFixture, "urn:li:comment:42", "urn:li:fs_comment:opaque", 1)
					if mode == "foreign" {
						raw = strings.ReplaceAll(raw, "own42", "other")
					}
					if count == 1 && mode == "edit" {
						raw = strings.ReplaceAll(raw, "test comment", "edited")
					}
					if count == 1 && mode == "delete" {
						return response(r, 404, ""), nil
					}
					return response(r, 200, raw), nil
				}
				count++
				if mode == "delete" {
					return response(r, 204, ""), nil
				}
				return response(r, 500, `{"data":{},"included":[]}`), nil
			})
			c.verifiedMember.Store(fixtureSender)
			const u = "urn:li:comment:(urn:li:activity:90,42)"
			var e error
			if mode == "delete" {
				e = c.DeleteFeedComment(context.Background(), fixtureSender, fixturePost, u, "test comment")
			} else {
				e = c.EditFeedComment(context.Background(), fixtureSender, fixturePost, u, "test comment", "edited")
			}
			if mode == "foreign" {
				if count != 0 || !errors.Is(e, ErrFeedConflict) {
					t.Fatal(count, e)
				}
				return
			}
			if count != 1 || (mode == "unchanged" && !errors.Is(e, ErrWriteUnknown)) || (mode != "unchanged" && e != nil) {
				t.Fatal(e, count)
			}
		})
	}
}
func TestFeedCommentCreationProof(t *testing.T) {
	for _, other := range []bool{false, true} {
		c := offlineClient(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" {
				t.Fatal("unexpected send")
			}
			raw := strings.Replace(feedCommentFixture, "urn:li:comment:42", "urn:li:fs_comment:opaque", 1)
			if other {
				raw = strings.ReplaceAll(raw, "own42", "someone")
			}
			return response(r, 200, raw), nil
		})
		c.verifiedMember.Store(fixtureSender)
		r := `{"data":{"$type":"com.linkedin.voyager.dash.social.NormComment","*singleComment":"urn:li:collection:1","entityUrn":"urn:li:fsd_normComment:urn:li:fsd_comment:(42,urn:li:activity:90)"},"included":[]}`
		_, ok := c.confirmCommentReference(context.Background(), []byte(r), "urn:li:fsd_comment:(42,urn:li:activity:90)", "", &CommentTarget{PostURN: fixturePost, ActivityURN: "urn:li:activity:90"}, "test comment", fixtureSender)
		if ok == other {
			t.Fatal("author proof", ok)
		}
	}
}
