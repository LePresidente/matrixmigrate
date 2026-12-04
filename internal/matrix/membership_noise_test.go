package matrix

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aligundogdu/matrixmigrate/internal/mattermost"
)

// noiseServer is a homeserver that answers member lists from members and records every
// request that would leave a visible membership or state event in a room's timeline.
type noiseServer struct {
	mu        sync.Mutex
	adminJoin []string // rooms the admin joined itself
	leaves    []string // rooms the admin left
	forced    []string // user@room force-joins through the admin API
	statePuts []string // state events written
}

func newNoiseServer(t *testing.T, members map[string][]string) (*httptest.Server, *noiseServer) {
	t.Helper()
	rec := &noiseServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		path := r.URL.Path
		switch {
		case strings.HasPrefix(path, "/_synapse/admin/v1/rooms/") && strings.HasSuffix(path, "/members"):
			roomID := strings.TrimSuffix(strings.TrimPrefix(path, "/_synapse/admin/v1/rooms/"), "/members")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"members": members[roomID]})
		case strings.HasPrefix(path, "/_synapse/admin/v1/join/"):
			var body struct {
				UserID string `json:"user_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec.forced = append(rec.forced, body.UserID+"@"+strings.TrimPrefix(path, "/_synapse/admin/v1/join/"))
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(path, "/join") && r.Method == http.MethodPost:
			rec.adminJoin = append(rec.adminJoin, path)
			_, _ = w.Write([]byte(`{"room_id":"!r:example.com"}`))
		case strings.HasSuffix(path, "/leave"):
			rec.leaves = append(rec.leaves, path)
			_, _ = w.Write([]byte(`{}`))
		case strings.Contains(path, "/state/") && r.Method == http.MethodPut:
			rec.statePuts = append(rec.statePuts, path)
			_, _ = w.Write([]byte(`{"event_id":"$e"}`))
		case strings.HasSuffix(path, "/account/whoami"):
			_, _ = w.Write([]byte(`{"user_id":"@matrixmigrate:example.com"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestApplyChannelMembershipsLeavesExistingMembersAlone(t *testing.T) {
	srv, rec := newNoiseServer(t, map[string][]string{
		"!room:example.com": {"@alice:example.com", "@bob_dev:example.com"},
	})
	c := NewClient(srv.URL, "admin-token", "example.com")
	c.SetForceJoin(true)
	i := NewImporter(c)

	channels := []mattermost.Channel{{ID: "c1", Type: "O", DisplayName: "town-square"}}
	users := []mattermost.User{{ID: "u_alice", Username: "alice"}, {ID: "u_bob", Username: "bob_dev"}}
	members := []mattermost.ChannelMember{{ChannelID: "c1", UserID: "u_alice"}, {ChannelID: "c1", UserID: "u_bob"}}
	userMapping := map[string]string{"u_alice": "@alice:example.com", "u_bob": "@bob_dev:example.com"}
	roomMapping := map[string]string{"c1": "!room:example.com"}

	stats, err := i.ApplyChannelMemberships(channels, users, members, userMapping, roomMapping, "", nil)
	if err != nil {
		t.Fatalf("ApplyChannelMemberships: %v", err)
	}
	if len(rec.adminJoin) != 0 || len(rec.forced) != 0 || len(rec.leaves) != 0 {
		t.Fatalf("a re-run with nothing to add must not touch the room: admin joins %v, force-joins %v, leaves %v",
			rec.adminJoin, rec.forced, rec.leaves)
	}
	if stats.MembersAdded != 0 || stats.MembersSkipped != 2 {
		t.Errorf("added=%d skipped=%d, want 0 and 2", stats.MembersAdded, stats.MembersSkipped)
	}
}

func TestApplyChannelMembershipsAddsMissingMemberWithoutLeaving(t *testing.T) {
	srv, rec := newNoiseServer(t, map[string][]string{
		"!room:example.com": {"@alice:example.com"},
	})
	c := NewClient(srv.URL, "admin-token", "example.com")
	c.SetASToken("as-token") // the old inline leave only ran with an AS token
	c.SetForceJoin(true)
	i := NewImporter(c)

	channels := []mattermost.Channel{{ID: "c1", Type: "O", DisplayName: "town-square"}}
	users := []mattermost.User{{ID: "u_alice", Username: "alice"}, {ID: "u_bob", Username: "bob_dev"}}
	members := []mattermost.ChannelMember{{ChannelID: "c1", UserID: "u_alice"}, {ChannelID: "c1", UserID: "u_bob"}}
	userMapping := map[string]string{"u_alice": "@alice:example.com", "u_bob": "@bob_dev:example.com"}
	roomMapping := map[string]string{"c1": "!room:example.com"}

	stats, err := i.ApplyChannelMemberships(channels, users, members, userMapping, roomMapping, "", nil)
	if err != nil {
		t.Fatalf("ApplyChannelMemberships: %v", err)
	}
	if len(rec.forced) != 1 || !strings.HasPrefix(rec.forced[0], "@bob_dev:example.com@") {
		t.Fatalf("only bob should be force-joined, got %v", rec.forced)
	}
	if len(rec.leaves) != 0 {
		t.Fatalf("the admin must stay until import leave-rooms, but left %v", rec.leaves)
	}
	if stats.MembersAdded != 1 {
		t.Errorf("MembersAdded = %d, want 1", stats.MembersAdded)
	}
}

func TestApplyChannelMembershipsSkipsPowerLevelsForUnchangedGroupRoom(t *testing.T) {
	srv, rec := newNoiseServer(t, map[string][]string{
		"!group:example.com": {"@alice:example.com", "@bob_dev:example.com"},
	})
	c := NewClient(srv.URL, "admin-token", "example.com")
	c.SetForceJoin(true)
	i := NewImporter(c)

	channels := []mattermost.Channel{{ID: "g1", Type: "G", DisplayName: "alice, bob_dev"}}
	users := []mattermost.User{{ID: "u_alice", Username: "alice"}, {ID: "u_bob", Username: "bob_dev"}}
	members := []mattermost.ChannelMember{{ChannelID: "g1", UserID: "u_alice"}, {ChannelID: "g1", UserID: "u_bob"}}
	userMapping := map[string]string{"u_alice": "@alice:example.com", "u_bob": "@bob_dev:example.com"}
	roomMapping := map[string]string{"g1": "!group:example.com"}

	if _, err := i.ApplyChannelMemberships(channels, users, members, userMapping, roomMapping, "", nil); err != nil {
		t.Fatalf("ApplyChannelMemberships: %v", err)
	}
	if len(rec.statePuts) != 0 || len(rec.adminJoin) != 0 {
		t.Fatalf("an unchanged group room must not be written to: state %v, admin joins %v", rec.statePuts, rec.adminJoin)
	}
}

func TestApplyTeamMembershipsLeavesExistingMembersAlone(t *testing.T) {
	srv, rec := newNoiseServer(t, map[string][]string{
		"!space:example.com": {"@alice:example.com"},
	})
	c := NewClient(srv.URL, "admin-token", "example.com")
	c.SetASToken("as-token") // the old inline leave only ran with an AS token
	c.SetForceJoin(true)
	i := NewImporter(c)

	users := []mattermost.User{{ID: "u_alice", Username: "alice"}, {ID: "u_bob", Username: "bob_dev"}}
	teamMembers := []mattermost.TeamMember{{TeamID: "t1", UserID: "u_alice"}, {TeamID: "t1", UserID: "u_bob"}}
	userMapping := map[string]string{"u_alice": "@alice:example.com", "u_bob": "@bob_dev:example.com"}

	stats, err := i.ApplyTeamMemberships(teamMembers, users, userMapping,
		map[string]string{"t1": "!space:example.com"}, "@alice:example.com", nil)
	if err != nil {
		t.Fatalf("ApplyTeamMemberships: %v", err)
	}
	if len(rec.forced) != 1 || !strings.HasPrefix(rec.forced[0], "@bob_dev:example.com@") {
		t.Fatalf("only bob should be force-joined, got %v", rec.forced)
	}
	if len(rec.leaves) != 0 {
		t.Fatalf("the admin must stay until import leave-rooms, but left %v", rec.leaves)
	}
	if stats.MembersAdded != 1 || stats.MembersSkipped != 1 {
		t.Errorf("added=%d skipped=%d, want 1 and 1", stats.MembersAdded, stats.MembersSkipped)
	}
}

func TestRoomMemberCacheFallsBackWhenListUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"nope"}`))
	}))
	t.Cleanup(srv.Close)
	cache := newRoomMemberCache(NewClient(srv.URL, "admin-token", "example.com"))
	if cache.has("!room:example.com", "@alice:example.com") {
		t.Fatal("an unreadable member list must not report anyone as present")
	}
}

func TestUnimportedPostsDropsMappedPosts(t *testing.T) {
	posts := []mattermost.Post{{ID: "p1"}, {ID: "p2"}, {ID: "p3"}}
	got := unimportedPosts(posts, map[string]string{"p2": "$event"})
	if len(got) != 2 || got[0].ID != "p1" || got[1].ID != "p3" {
		t.Fatalf("unimportedPosts = %v, want p1 and p3", got)
	}
}
