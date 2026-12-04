package matrix

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/aligundogdu/matrixmigrate/internal/logger"
	"github.com/aligundogdu/matrixmigrate/internal/mattermost"
)

// HistoryMembership is a room membership the import created only so that a past author
// could be impersonated while their messages were replayed. It is recorded so the caller
// can undo it afterwards - see LeaveHistoryMemberships.
type HistoryMembership struct {
	RoomID string
	UserID string
}

// roomMemberIDs lists a room's joined members through the Synapse admin API.
//
// The client already has joinedMemberIDs, but that asks as a user who must themselves be in
// the room - which is exactly what is unknown here. The admin route needs no membership.
func (c *Client) roomMemberIDs(roomID string) ([]string, error) {
	endpoint := fmt.Sprintf("/_synapse/admin/v1/rooms/%s/members", url.PathEscape(roomID))
	body, statusCode, err := c.doRequest("GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Members []string `json:"members"`
		Errcode string   `json:"errcode"`
		Error   string   `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("API error (%d): %s - %s", statusCode, resp.Errcode, resp.Error)
	}
	return resp.Members, nil
}

// roomMemberCache answers "is this user already joined to this room?" from the Synapse admin
// API, which needs no membership of its own, asking once per room.
//
// It exists so a re-run can tell an already-applied membership from a missing one without
// joining the admin to the room first. An admin join is not free: it is a visible event in
// the room's timeline, and with the leave that follows it was showing up as a join/leave pair
// in every room on every nightly run.
type roomMemberCache struct {
	client  *Client
	members map[string]map[string]struct{} // nil entry: the list could not be read
}

func newRoomMemberCache(client *Client) *roomMemberCache {
	return &roomMemberCache{client: client, members: make(map[string]map[string]struct{})}
}

// has reports whether userID is a joined member of roomID. Any doubt - no admin token, or the
// member list could not be read - answers false, so the caller does what it did before this
// check existed rather than skipping a membership that may be missing.
func (c *roomMemberCache) has(roomID, userID string) bool {
	if !c.client.HasAdminToken() {
		return false
	}
	set, seen := c.members[roomID]
	if !seen {
		ids, err := c.client.roomMemberIDs(roomID)
		if err != nil {
			logger.Debug("roomMemberCache: member list for %s unavailable (%v); applying memberships without the check", roomID, err)
		} else {
			set = make(map[string]struct{}, len(ids))
			for _, id := range ids {
				set[id] = struct{}{}
			}
		}
		c.members[roomID] = set
	}
	_, ok := set[userID]
	return ok
}

// ensureHistoryAuthorsJoined joins every past author of a room's messages who is not
// currently a member of it.
//
// Membership import works from the *current* channel membership, but history is written by
// whoever was there at the time. Anyone who has since left the channel is therefore absent
// from the room, and the application service cannot send as a non-member: the homeserver
// answers M_FORBIDDEN and the message is lost. On this deployment that accounted for 4937 of
// 5703 failed sends, spread over 98 channels.
//
// The joins are deliberately recorded rather than left implicit, because being re-added to a
// conversation you left is a visible change to the account - see LeaveHistoryMemberships for
// the other half.
func (i *Importer) ensureHistoryAuthorsJoined(
	posts []mattermost.Post,
	channelToRoom map[string]string,
	userMapping map[string]string,
) []HistoryMembership {
	if !i.client.HasAdminToken() {
		logger.Warn("No admin token: cannot join past authors to their rooms; messages from anyone who left a channel will fail with M_FORBIDDEN")
		return nil
	}

	// Distinct authors per room. System messages are skipped for the same reason the import
	// skips them: they are never replayed, so their sender needs no membership.
	authorsByRoom := make(map[string]map[string]struct{})
	for idx := range posts {
		post := &posts[idx]
		if post.IsSystemMessage() {
			continue
		}
		roomID, ok := channelToRoom[post.ChannelID]
		if !ok {
			continue
		}
		mxid, mapped := userMapping[post.UserID]
		if !mapped || mxid == "" {
			continue
		}
		if _, seen := authorsByRoom[roomID]; !seen {
			authorsByRoom[roomID] = make(map[string]struct{})
		}
		authorsByRoom[roomID][mxid] = struct{}{}
	}

	rooms := make([]string, 0, len(authorsByRoom))
	for roomID := range authorsByRoom {
		rooms = append(rooms, roomID)
	}
	sort.Strings(rooms)

	var joined []HistoryMembership
	failed := 0
	for idx, roomID := range rooms {
		if i.stopForInterrupt("past-author membership", idx, len(rooms)) {
			break
		}
		current, err := i.client.roomMemberIDs(roomID)
		if err != nil {
			// Without the member list a past author cannot be told from a current member.
			// Joining everyone would record real members as joined-by-us, and the cleanup
			// would then remove them from their own room. Skip the room instead: the send path
			// recovers genuinely absent authors one at a time, on the homeserver's word.
			logger.Warn("Could not list members of room %s (%v); not joining past authors there, absent ones are joined on first refused send", roomID, err)
			continue
		}
		member := make(map[string]struct{}, len(current))
		for _, id := range current {
			member[id] = struct{}{}
		}

		missing := make([]string, 0)
		for mxid := range authorsByRoom[roomID] {
			if _, ok := member[mxid]; !ok {
				missing = append(missing, mxid)
			}
		}
		if len(missing) == 0 {
			continue
		}
		sort.Strings(missing)

		if err := i.ensureAdminCanActIn(roomID, current); err != nil {
			logger.Warn("Could not put the admin in room %s (%v); %d past author(s) will fail to send", roomID, err, len(missing))
			failed += len(missing)
			continue
		}
		for _, mxid := range missing {
			hm := HistoryMembership{RoomID: roomID, UserID: mxid}
			i.recordHistoryJoin(hm)
			if err := i.client.ForceJoinUser(roomID, mxid); err != nil {
				logger.Warn("Could not join past author %s to room %s: %v", mxid, roomID, err)
				failed++
				if !isDefiniteRefusal(err) {
					// The join may have been applied anyway: keep it tracked for the cleanup.
					joined = append(joined, hm)
				}
				continue
			}
			joined = append(joined, hm)
		}
	}

	if len(joined) > 0 || failed > 0 {
		logger.Info("Past-author membership: %d (user,room) pair(s) tracked for cleanup, %d join(s) failed", len(joined), failed)
	}
	return joined
}

// maxHistoryInviteCandidates caps how many existing members are asked to invite the admin.
// The first willing one ends the loop; the cap only bounds the cost when none can.
const maxHistoryInviteCandidates = 12

// ensureAdminCanActIn puts the admin in a room so force-joins are possible.
//
// The plain join works for public rooms. Invite-only and space-restricted rooms refuse it:
// Synapse answers M_FORBIDDEN, and since force-joining requires the admin to be in the room
// already, the whole repair stalls. On this deployment that was not an edge case - it was
// every room that mattered, 72 of them, blocking all 134 past-author joins.
//
// The recovery is the one ApplyChannelMemberships already uses: have somebody who is in the
// room invite the admin, through the application service. Existing members are the natural
// candidates, and unlike room creation this code has the member list to hand.
func (i *Importer) ensureAdminCanActIn(roomID string, currentMembers []string) error {
	if err := i.client.ensureAdminInRoom(roomID); err == nil {
		return err
	} else if !isRoomClosedErr(err) {
		return err
	}

	if !i.client.HasASToken() {
		return fmt.Errorf("room %s is invite-only and there is no AS token to arrange an invite", roomID)
	}

	me, err := i.client.WhoAmI()
	if err != nil || me == nil {
		return fmt.Errorf("whoami: %w", err)
	}

	inviters := make([]string, 0, maxHistoryInviteCandidates)
	for _, member := range currentMembers {
		if member == "" || member == me.UserID {
			continue
		}
		inviters = append(inviters, member)
		if len(inviters) >= maxHistoryInviteCandidates {
			break
		}
	}
	if len(inviters) == 0 {
		return fmt.Errorf("room %s is invite-only and has no other member who could invite the admin", roomID)
	}

	// ensureAdminInRoomWithPower treats the first argument as the owner and the rest as
	// fallback inviters, trying each until one succeeds.
	return i.client.ensureAdminInRoomWithPower(roomID, inviters[0], RoomOwnerPowerLevel, inviters[1:]...)
}

// isRoomClosedErr reports whether err is a room refusing an uninvited join, as opposed to a
// failure that arranging an invite would not fix.
//
// Synapse 1.159 and earlier refuse the plain join of a restricted room with 403 M_FORBIDDEN.
// Synapse 1.162 answers the same request with 404 M_UNKNOWN "Can't join remote room because
// no servers that are in the room have been provided" - the wording of its restricted-join
// path, even though the room is local. That is why a 404 is in the list; it is matched on the
// message, so other 404s (an unknown room, say) are still not treated as a closed room.
func isRoomClosedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if strings.Contains(msg, "Can't join remote room") {
		return true
	}
	if !strings.Contains(msg, "M_FORBIDDEN") {
		return false
	}
	return strings.Contains(msg, "not invited") ||
		strings.Contains(msg, "required rooms/spaces") ||
		strings.Contains(msg, "invite-only")
}

// RoomOwnerPowerLevel is the power level preserve_owner_and_alias gives a room's owner.
// It is also how a forced owner is recognised after the fact: nothing else in a migrated
// room is granted 100.
const RoomOwnerPowerLevel = 100

// LeaveRoomsResult reports what the post-import withdrawal did.
type LeaveRoomsResult struct {
	Left    int // memberships withdrawn
	Kept    int // memberships deliberately preserved because the account owns the room
	Failed  int
	Skipped int // nothing to do (no AS token, no recorded joins)

	// Remaining lists the recorded history memberships that are still in place and should be
	// withdrawn by a later run: the leave failed, ownership could not be checked, or there was
	// no AS token to leave with. Memberships kept because the account owns the room are not
	// listed - keeping them is the intended end state.
	Remaining []HistoryMembership
}

// LeaveHistoryMemberships withdraws the memberships this migration created for its own
// convenience, and only those.
//
// Two kinds are undone: past authors joined so their messages could be replayed, and the
// migration's own admin account, which joins each room in order to operate on it. Matrix
// keeps events after their sender leaves, so the archive is unaffected by either.
//
// The exception is ownership. Where a channel's real creator was locked or no longer exists,
// room creation installs an admin account as the owner instead; that account holds
// RoomOwnerPowerLevel and is the only thing standing between the room and having nobody who
// can administer it. Those memberships are kept, whichever account they belong to.
func (i *Importer) LeaveHistoryMemberships() *LeaveRoomsResult {
	result := &LeaveRoomsResult{}

	if !i.client.HasASToken() {
		logger.Warn("No Application Service token: cannot withdraw memberships created for the import")
		result.Skipped = len(i.historyJoins)
		result.Remaining = uniqueHistoryMemberships(i.historyJoins)
		return result
	}

	// The admin's own memberships are withdrawn too, so resolve who that is.
	adminID := ""
	if me, err := i.client.WhoAmI(); err == nil && me != nil {
		adminID = me.UserID
	}

	type membership struct{ roomID, userID string }
	pending := make([]membership, 0, len(i.historyJoins))
	seen := make(map[membership]struct{})
	// recorded marks the history joins, as opposed to the admin's own memberships added
	// below: only the former are reported back as Remaining. The admin's leftovers are swept
	// from the asset mapping by 'import leave-rooms' and need no record of their own.
	recorded := make(map[membership]bool)
	for _, hm := range i.historyJoins {
		m := membership{hm.RoomID, hm.UserID}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		recorded[m] = true
		pending = append(pending, m)
	}
	if adminID != "" {
		for _, roomID := range i.client.AdminJoinedRooms() {
			m := membership{roomID, adminID}
			if _, dup := seen[m]; dup {
				continue
			}
			seen[m] = struct{}{}
			pending = append(pending, m)
		}
	}

	sort.Slice(pending, func(a, b int) bool {
		if pending[a].roomID != pending[b].roomID {
			return pending[a].roomID < pending[b].roomID
		}
		return pending[a].userID < pending[b].userID
	})

	// Power levels are per room and every membership in a room asks the same question, so
	// resolve each room once.
	ownerCache := make(map[string]map[string]int)
	unknownOwnership := make(map[string]bool)
	stillInPlace := func(m membership) {
		if recorded[m] {
			result.Remaining = append(result.Remaining, HistoryMembership{RoomID: m.roomID, UserID: m.userID})
		}
	}
	for _, m := range pending {
		levels, cached := ownerCache[m.roomID]
		if !cached {
			levels = make(map[string]int)
			content, err := i.client.getPowerLevels(m.roomID)
			if err != nil || content == nil {
				// Unknown ownership: keep every membership in this room. Leaving a room that
				// turns out to have no other administrator is not recoverable without a
				// server admin, so an unnecessary membership is the cheaper mistake.
				logger.Warn("Could not read power levels for room %s (%v); keeping memberships in place", m.roomID, err)
				unknownOwnership[m.roomID] = true
			} else {
				for user, level := range content.Users {
					levels[user] = level
				}
			}
			ownerCache[m.roomID] = levels
		}

		if unknownOwnership[m.roomID] {
			// Kept for now, not for good: a later run may be able to read the power levels.
			result.Kept++
			stillInPlace(m)
			continue
		}

		if levels[m.userID] >= RoomOwnerPowerLevel {
			logger.Info("Keeping %s in room %s: holds power level %d, so it is the room's owner", m.userID, m.roomID, levels[m.userID])
			result.Kept++
			continue
		}

		var err error
		if m.userID == adminID {
			err = i.client.LeaveRoom(m.roomID)
		} else {
			err = i.client.LeaveRoomAsUser(m.roomID, m.userID)
		}
		if err != nil {
			logger.Warn("Could not remove %s from room %s: %v", m.userID, m.roomID, err)
			result.Failed++
			stillInPlace(m)
			continue
		}
		result.Left++
	}

	logger.Info("Post-import membership cleanup: left %d, kept %d owner membership(s), %d failed",
		result.Left, result.Kept, result.Failed)
	return result
}

// uniqueHistoryMemberships returns memberships with duplicates removed, first occurrence
// first.
func uniqueHistoryMemberships(memberships []HistoryMembership) []HistoryMembership {
	out := make([]HistoryMembership, 0, len(memberships))
	seen := make(map[HistoryMembership]struct{}, len(memberships))
	for _, hm := range memberships {
		if _, dup := seen[hm]; dup {
			continue
		}
		seen[hm] = struct{}{}
		out = append(out, hm)
	}
	return out
}

// ensureFallbackSenderInRoom joins the application service's own user to roomID.
//
// When a post's author has no Matrix user -- a Mattermost account deleted outright, so there
// was nobody to create -- the import sends the message as the AS bot instead. That account is
// subject to the same rule as any other sender: it cannot post to a room it is not in.
// Nothing else in the migration ever joins it, so on this deployment every such message
// failed, 766 of them.
//
// Rooms are remembered so a channel full of orphaned posts costs one join, not one per post.
// A failure is remembered too, for the rest of the run: retrying a room that refused cost 535
// requests in one live run and drew rate-limit responses. A failure while the run is being
// interrupted says nothing about the room, so that one is not remembered.
func (i *Importer) ensureFallbackSenderInRoom(roomID string) error {
	if i.fallbackSenderRooms == nil {
		i.fallbackSenderRooms = make(map[string]struct{})
	}
	if _, done := i.fallbackSenderRooms[roomID]; done {
		return nil
	}
	if i.fallbackSenderFailures == nil {
		i.fallbackSenderFailures = make(map[string]error)
	}
	if prev, failed := i.fallbackSenderFailures[roomID]; failed {
		return prev
	}
	err := i.joinFallbackSender(roomID)
	if err != nil && !i.isInterrupted() {
		i.fallbackSenderFailures[roomID] = err
	}
	return err
}

// joinFallbackSender does the work of ensureFallbackSenderInRoom for a room not yet seen.
func (i *Importer) joinFallbackSender(roomID string) error {

	botID, err := i.client.ASBotUserID()
	if err != nil {
		return err
	}
	if !i.client.HasAdminToken() {
		return fmt.Errorf("no admin token: cannot join the fallback sender %s to %s", botID, roomID)
	}
	members, merr := i.client.roomMemberIDs(roomID)
	if merr != nil {
		logger.Debug("ensureFallbackSenderInRoom: member list for %s unavailable (%v)", roomID, merr)
	}
	if err := i.ensureAdminCanActIn(roomID, members); err != nil {
		return fmt.Errorf("admin could not enter %s: %w", roomID, err)
	}
	hm := HistoryMembership{RoomID: roomID, UserID: botID}
	i.recordHistoryJoin(hm)
	if err := i.client.ForceJoinUser(roomID, botID); err != nil {
		if !isDefiniteRefusal(err) {
			// The join may have been applied anyway: keep it tracked for the cleanup.
			i.historyJoins = append(i.historyJoins, hm)
		}
		return fmt.Errorf("could not join fallback sender %s to %s: %w", botID, roomID, err)
	}

	i.fallbackSenderRooms[roomID] = struct{}{}
	i.historyJoins = append(i.historyJoins, hm)
	return nil
}

// isNotInRoomErr reports whether err is the homeserver refusing a send because the sender is
// not a member of the room. Matched on M_FORBIDDEN plus the "not in room" phrasing, because
// M_FORBIDDEN alone also covers cases joining would not fix.
func isNotInRoomErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "M_FORBIDDEN") && strings.Contains(msg, "not in room")
}

// sendWithMembershipRecovery sends a message through send and, if the homeserver refuses it
// because the sender is not in the room, repairs the membership and tries again. send is
// called with the sender to use - senderID first, then "" for the fallback sender - so the
// same recovery serves root messages and thread replies alike.
//
// The membership pre-pass covers the authors known from the export, but it cannot cover
// everything: a room's membership can change under a run that lasts days, and a post can name
// an author the pre-pass never saw. This is the safety net for those, so a recoverable
// refusal costs one join instead of one lost message.
//
// The returned note describes what recovery was needed, empty when the first attempt worked.
func (i *Importer) sendWithMembershipRecovery(roomID, senderID string, send func(senderID string) (*SendMessageResponse, error)) (*SendMessageResponse, string, error) {
	resp, err := send(senderID)
	if err == nil || !isNotInRoomErr(err) {
		return resp, "", err
	}

	// The sender is known but absent: join them, exactly as the pre-pass would have.
	if senderID != "" && i.client.HasAdminToken() {
		members, _ := i.client.roomMemberIDs(roomID)
		if jerr := i.ensureAdminCanActIn(roomID, members); jerr == nil {
			hm := HistoryMembership{RoomID: roomID, UserID: senderID}
			i.recordHistoryJoin(hm)
			if jerr = i.client.ForceJoinUser(roomID, senderID); jerr == nil {
				i.historyJoins = append(i.historyJoins, hm)
				if resp, err = send(senderID); err == nil {
					return resp, "recovered: joined sender to room", nil
				}
			} else if !isDefiniteRefusal(jerr) {
				// The join may have been applied anyway: keep it tracked for the cleanup.
				i.historyJoins = append(i.historyJoins, hm)
			}
		}
	}

	// Still refused. Losing the message outright is worse than losing its authorship, so try
	// the fallback sender -- but only after making sure it is itself in the room.
	if senderID != "" {
		if ferr := i.ensureFallbackSenderInRoom(roomID); ferr == nil {
			if resp, berr := send(""); berr == nil {
				return resp, "recovered: sent as fallback sender, original author could not be joined", nil
			}
		}
	}

	return nil, "", err
}
