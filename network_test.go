package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestNetworkDirectTraversal(t *testing.T) {
	const fixture = `{"data":{"paging":{"start":49,"count":49},"*elements":["urn:li:fsd_connection:direct"]},"included":[
 {"entityUrn":"urn:li:fsd_connection:direct","connectedMember":"urn:li:fsd_profile:direct","createdAt":12345},
 {"$type":"com.linkedin.voyager.dash.identity.profile.Profile","entityUrn":"urn:li:fsd_profile:other","firstName":"Unrelated"},
 {"$type":"com.linkedin.voyager.dash.identity.profile.Profile","entityUrn":"urn:li:fsd_profile:direct","firstName":"Sample","lastName":"User","publicIdentifier":"sample-user","headline":"Founder","email":"secret"}]}`
	calls := 0
	c := offlineClient(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.Query().Get("count") != "49" || r.URL.Query().Get("start") != "49" {
			t.Fatal("wrong request")
		}
		return response(r, 200, fixture), nil
	})
	c.verifiedMember.Store(fixtureSender)
	p, e := c.ReadMemberNetwork(context.Background(), fixtureSender, NetworkQuery{Degree: 1, Start: 49})
	if e != nil || len(p.Members) != 1 || p.Members[0].Name != "Sample User" || p.Members[0].ConnectedAt != 12345 || p.NextStart != nil || p.Total != nil || calls != 1 {
		t.Fatal(p, e)
	}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), "secret") || strings.Contains(string(b), "Unrelated") {
		t.Fatal("returned unrelated information")
	}
	for _, q := range []NetworkQuery{{Degree: 3}, {Degree: 2, Start: 1000}, {Degree: 1, Keywords: "bad"}, {Degree: 2, ConnectionOf: "urn:li:fsd_profile:x),other:List("}, {Degree: 1, ConnectionOf: fixtureSender}} {
		if _, e := c.ReadMemberNetwork(context.Background(), fixtureSender, q); !errors.Is(e, ErrInvalidParams) {
			t.Fatal(q, e)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestNetworkSearchProvenance(t *testing.T) {
	const fixture = `{"data":{"data":{"searchDashClustersByAll":{"paging":{"start":0,"count":10,"total":1000},"elements":[{"items":[{"item":{"*entityResult":"urn:li:fsd_entityResultViewModel:(urn:li:fsd_profile:a,SEARCH_SRP,DEFAULT)"}},{"item":{"*entityResult":"urn:li:fsd_entityResultViewModel:(urn:li:fsd_profile:b,SEARCH_SRP,DEFAULT)"}}]}]}}},"included":[
 {"$type":"com.linkedin.voyager.dash.search.EntityResultViewModel","entityUrn":"urn:li:fsd_entityResultViewModel:(urn:li:fsd_profile:b,SEARCH_SRP,DEFAULT)","badgeText":{"text":"• 2nd"},"entityCustomTrackingInfo":{"memberDistance":"DISTANCE_1"},"title":{"text":"Wrong distance"},"navigationUrl":"https://www.linkedin.com/in/b/"},
 {"$type":"com.linkedin.voyager.dash.search.EntityResultViewModel","entityUrn":"urn:li:fsd_entityResultViewModel:(urn:li:fsd_profile:a,SEARCH_SRP,DEFAULT)","badgeText":{"text":"• 2nd"},"entityCustomTrackingInfo":{"memberDistance":"DISTANCE_2"},"title":{"text":"Sample User"},"navigationUrl":"https://www.linkedin.com/in/sample/?tracking=other","insightsResolutionResults":[{"simpleInsight":{"searchActionType":"SEE_MUTUAL_CONNECTIONS","title":{"text":"Two mutual connections"}}}]}]}`
	c := offlineClient(func(r *http.Request) (*http.Response, error) {
		v := r.URL.Query().Get("variables")
		if !strings.Contains(v, "network,value:List(S)") || !strings.Contains(v, "connectionOf,value:List(peer)") {
			t.Fatal(v)
		}
		return response(r, 200, fixture), nil
	})
	c.verifiedMember.Store(fixtureSender)
	p, e := c.ReadMemberNetwork(context.Background(), fixtureSender, NetworkQuery{Degree: 2, ConnectionOf: "urn:li:fsd_profile:peer"})
	if e != nil || len(p.Members) != 1 || p.Omitted != 1 || p.NextStart == nil || *p.NextStart != 10 || p.Members[0].MutualContext != "Two mutual connections" || p.Members[0].ProfileURL != baseURL+"/in/sample/" {
		t.Fatal(p, e)
	}
	if _, e := networkSearch([]byte(fixture), fixtureSender, NetworkQuery{Degree: 2, Start: 10}); !errors.Is(e, ErrParseFailed) {
		t.Fatal(e)
	}
}
