package adapter_test

import (
	"testing"
	"time"

	"github.com/tinode/chat/server/auth"
	"github.com/tinode/chat/server/store"
	"github.com/tinode/chat/server/store/types"
)

// TINODE_DELETE_TEST_CONFIG must point to an isolated store configuration.
// The test resets its database. Run with the corresponding adapter build tag.
func TestDeleteGroupOwner(t *testing.T) {
	openIntegrationStore(t, "TINODE_DELETE_TEST_CONFIG")
	for _, tc := range []struct {
		name             string
		channel, deleted bool
	}{
		{name: "group"},
		{name: "channel", channel: true},
		{name: "soft-deleted group", deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkDeleteGroupOwner(t, tc.channel, tc.deleted)
		})
	}
}

func checkDeleteGroupOwner(t *testing.T, channel, deleted bool) {
	a := store.Store.GetAdapter()
	owner, member := store.Store.GetUid(), store.Store.GetUid()
	for _, id := range []types.Uid{owner, member} {
		u := &types.User{}
		u.SetUid(id)
		u.InitTimes()
		if err := a.UserCreate(u); err != nil {
			t.Fatal(err)
		}
	}
	login := "basic:" + owner.String()
	if err := a.AuthAddRecord(owner, "basic", login, auth.LevelAuth, []byte("test"), time.Time{}); err != nil {
		t.Fatal(err)
	}
	group := &types.Topic{Owner: owner.String(), UseBt: channel}
	group.Id = "grp" + store.Store.GetUidString()
	group.InitTimes()
	group.TouchedAt = group.CreatedAt
	if err := a.TopicCreate(group); err != nil {
		t.Fatal(err)
	}
	memberTopic := group.Id
	if channel {
		memberTopic = types.GrpToChn(group.Id)
	}
	for _, sub := range []*types.Subscription{
		{Topic: owner.UserId(), User: owner.String(), ModeGiven: types.ModeCSelf, ModeWant: types.ModeCSelf},
		{Topic: group.Id, User: owner.String(), ModeGiven: types.ModeCFull, ModeWant: types.ModeCFull},
		{Topic: memberTopic, User: member.String(), ModeGiven: types.ModeRead, ModeWant: types.ModeRead},
	} {
		sub.InitTimes()
		if err := a.TopicShare(sub.Topic, []*types.Subscription{sub}); err != nil {
			t.Fatal(err)
		}
	}
	if deleted {
		if err := a.TopicDelete(group.Id, channel, false); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := a.SubscriptionGet(memberTopic, member, true); err != nil || got == nil {
		t.Fatalf("missing subscription to %s before deletion: %v", memberTopic, err)
	}

	if err := a.UserDelete(owner, true); err != nil {
		t.Fatal(err)
	}
	if got, err := a.UserGet(owner); err != nil || got != nil {
		t.Errorf("owner after deletion: %v, %v", got, err)
	}
	if id, _, _, _, err := a.AuthGetUniqueRecord(login); err != nil || !id.IsZero() {
		t.Errorf("login after deletion: %v, %v", id, err)
	}
	if got, err := a.TopicGet(group.Id); err != nil || got != nil {
		t.Errorf("group after deletion: %v, %v", got, err)
	}
	if got, err := a.SubscriptionGet(memberTopic, member, true); err != nil || got != nil {
		t.Errorf("subscription to %s after deletion: %v, %v", memberTopic, got, err)
	}
	if got, err := a.UserGet(member); err != nil || got == nil {
		t.Errorf("missing member account after deletion: %v", err)
	}
}
