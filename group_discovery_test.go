package linkedin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

const groupFixture = `{"data":{"$type":"com.linkedin.voyager.dash.groups.Group","name":"Product Builders","entityUrn":"urn:li:fsd_group:415","description":{"text":"Product discussions"},"memberCount":123,"rules":{"text":"No unsolicited pitches"},"publicVisibility":false,"*viewerGroupMembership":"urn:li:fsd_groupMembership:(415,own42)"},"included":[{"$type":"com.linkedin.voyager.dash.groups.GroupMembership","entityUrn":"other","status":"OWNER"},{"$type":"com.linkedin.voyager.dash.groups.GroupMembership","entityUrn":"urn:li:fsd_groupMembership:(415,own42)","groupUrn":"urn:li:fsd_group:415","profileUrn":"urn:li:fsd_profile:own42","status":"NON_MEMBER"}]}`

func TestGroupViewerProof(t *testing.T) {
	for _, tc := range []struct{ from, to, want string }{
		{"NON_MEMBER", "MEMBER", "member"}, {"NON_MEMBER", "NON_MEMBER", "not_member"}, {"NON_MEMBER", "REQUESTED", "pending"}, {"NON_MEMBER", "UNRECOGNIZED", "unknown"},
		{"fsd_profile:own42", "fsd_profile:someone", ""}, {"fsd_group:415", "fsd_group:46", ""},
	} {
		c := offlineClient(func(r *http.Request) (*http.Response, error) {
			return response(r, 200, strings.ReplaceAll(groupFixture, tc.from, tc.to)), nil
		})
		c.verifiedMember.Store(fixtureSender)
		for _, id := range []string{"0", "01", "1?query=x", "../44", "-2"} {
			if _, e := c.GetGroup(context.Background(), id); !errors.Is(e, ErrInvalidParams) {
				t.Fatal(id)
			}
		}
		g, e := c.GetGroup(context.Background(), "415")
		if tc.want == "" {
			if !errors.Is(e, ErrParseFailed) {
				t.Fatal(tc, e)
			}
			continue
		}
		if e != nil || g.Membership != tc.want || g.IsMember != (tc.want == "member") || g.MemberCount != 123 || g.Rules != "No unsolicited pitches" || !g.IsPrivate {
			t.Fatal(tc, e, g)
		}
	}
}

func TestSearchGroupsOnlyLinkedInResults(t *testing.T) {
	c := offlineClient(func(r *http.Request) (*http.Response, error) {
		return response(r, 200, `{"data":{"data":{"searchDashClustersByAll":{"elements":[{"items":[{"*entityResult":"x"}]}]}}},"included":[
 {"$type":"com.linkedin.voyager.dash.search.EntityResultViewModel","entityUrn":"x","title":{"text":"Builders"},"primarySubtitle":{"text":"12K members"},"navigationUrl":"https://www.linkedin.com/groups/415/?tracking=secret"},
 {"$type":"com.linkedin.voyager.dash.search.EntityResultViewModel","title":{"text":"Other"},"navigationUrl":"https://elsewhere.example/groups/121/"},
 {"$type":"com.linkedin.voyager.dash.search.EntityResultViewModel","title":{"text":"Other"},"navigationUrl":"https://www.linkedin.com/in/3333/"}]}`), nil
	})
	rows, e := c.SearchGroups(context.Background(), GroupSearchParams{Keywords: "build"})
	if e != nil || len(rows) != 1 || rows[0].ID != "415" || rows[0].MemberSummary != "12K members" || strings.Contains(rows[0].GroupURL, "tracking") {
		t.Fatal(rows, e)
	}
}
func TestRequestGroupMembership(t *testing.T) {
	for _, tc := range []struct {
		before, after, want string
		n                   int
		err                 error
	}{
		{"NON_MEMBER", "REQUESTED", "pending", 1, nil}, {"NON_MEMBER", "MEMBER", "member", 1, nil}, {"NON_MEMBER", "NON_MEMBER", "unknown", 1, ErrWriteUnknown}, {"MEMBER", "", "member", 0, nil}, {"REQUESTED", "", "pending", 0, nil}, {"UNRECOGNIZED", "", "unknown", 0, ErrGroupState}, {"NON_MEMBER", "redirect", "unknown", 1, ErrWriteUnknown},
	} {
		n := 0
		c := offlineClient(func(r *http.Request) (*http.Response, error) {
			if r.Method == "POST" {
				n++
				b, _ := io.ReadAll(r.Body)
				if r.URL.Path != "/voyager/api/voyagerGroupsDashGroupMemberships" || r.URL.Query().Get("action") != "updateMembership" || string(b) != `{"actionType":"SEND_REQUEST","groupUrn":"urn:li:fsd_group:415","profileUrn":"urn:li:fsd_profile:own42"}` {
					t.Fatal("wrong request")
				}
				if tc.after == "redirect" {
					h := response(r, 307, "")
					h.Header.Set("Location", "https://www.linkedin.com/unexpected")
					return h, nil
				}
				return response(r, 204, ""), nil
			}
			status := tc.before
			if n > 0 {
				status = tc.after
			}
			return response(r, 200, strings.ReplaceAll(groupFixture, "NON_MEMBER", status)), nil
		})
		c.verifiedMember.Store(fixtureSender)
		if _, e := c.RequestGroupMembership(context.Background(), fixtureSender, "415", "Wrong"); !errors.Is(e, ErrGroupState) || n != 0 {
			t.Fatal(e)
		}
		if _, e := c.RequestGroupMembership(context.Background(), "urn:li:fsd_profile:other", "415", "Product Builders"); !errors.Is(e, ErrSenderIdentityMismatch) || n != 0 {
			t.Fatal(e)
		}
		got, e := c.RequestGroupMembership(context.Background(), fixtureSender, "415", "Product Builders")
		if !errors.Is(e, tc.err) || got.Dispatched != (tc.n == 1) || got.Membership != tc.want || n != tc.n {
			t.Fatal(tc, e, got, n)
		}
	}
}

func TestGroupFeedFiltersNonGroupRows(t *testing.T) {
	status := "REQUESTED"
	c := offlineClient(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "voyagerGroupsDashGroups") {
			return response(r, 200, strings.ReplaceAll(groupFixture, "NON_MEMBER", status)), nil
		}
		if status != "MEMBER" {
			t.Fatal("read feed without membership")
		}
		return response(r, 200, `{"data":{"data":{"feedDashGroupsUpdatesByGroupsFeed":{"*elements":["urn:li:fsd_update:(urn:li:activity:42,GROUP_FEED,X)","ad","foreign"]}}},"included":[{"$type":"com.linkedin.voyager.dash.feed.Update","entityUrn":"urn:li:fsd_update:(urn:li:activity:42,GROUP_FEED,X)","metadata":{"*group":"urn:li:fsd_group:415","backendUrn":"urn:li:activity:42"},"commentary":{"text":{"text":"Looking for a CRM"}},"actor":{"name":{"text":"Example"}}},{"entityUrn":"ad"},{"entityUrn":"foreign","metadata":{"*group":"urn:li:fsd_group:422","backendUrn":"urn:li:activity:88"},"commentary":{"text":{"text":"do not include"}}}]}`), nil
	})
	c.verifiedMember.Store(fixtureSender)
	p := GroupPostParams{GroupID: "415"}
	if _, e := c.GetGroupPosts(context.Background(), p); !errors.Is(e, ErrNotMember) {
		t.Fatal(e)
	}
	status = "MEMBER"
	posts, e := c.GetGroupPosts(context.Background(), p)
	if e != nil || len(posts) != 1 || posts[0].Text != "Looking for a CRM" || posts[0].AuthorName != "Example" {
		t.Fatal(posts, e)
	}
}

func TestListMyGroupsOnlyReferencedMemberships(t *testing.T) {
	c := offlineClient(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Query().Get("variables"), "membershipStatuses:List(MEMBER,MANAGER,OWNER),profileUrn:"+fixtureSender) {
			t.Fatal("wrong member filter")
		}
		return response(r, 200, `{"data":{"data":{"groupsDashGroupsByMember":{"*elements":["urn:li:fsd_group:415"]}}},"included":[{"$type":"com.linkedin.voyager.dash.groups.Group","name":"Suggested","entityUrn":"urn:li:fsd_group:907"},{"$type":"com.linkedin.voyager.dash.groups.Group","name":"Builders","entityUrn":"urn:li:fsd_group:415"}]}`), nil
	})
	c.verifiedMember.Store(fixtureSender)
	rows, e := c.ListMyGroups(context.Background(), 0, 10)
	if e != nil || len(rows) != 1 || !rows[0].IsMember || rows[0].ID != "415" {
		t.Fatal(e, rows)
	}
}
