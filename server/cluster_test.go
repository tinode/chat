package main

import (
	"net"
	"net/rpc"
	"testing"

	"github.com/tinode/chat/server/ringhash"
	"github.com/tinode/chat/server/store/types"
)

func TestClusterUserDeletion(t *testing.T) {
	oldCluster, oldSessions := globals.cluster, globals.sessionStore
	t.Cleanup(func() { globals.cluster, globals.sessionStore = oldCluster, oldSessions })

	ring := ringhash.New(clusterHashReplicas, nil)
	ring.Add("sender")
	globals.cluster = &Cluster{thisNodeName: "receiver", ring: ring}
	globals.sessionStore = &SessionStore{sessCache: make(map[string]*Session)}
	add := func(sid string, uid types.Uid) *Session {
		s := &Session{sid: sid, uid: uid, stop: make(chan any, 1)}
		globals.sessionStore.sessCache[sid] = s
		return s
	}
	first, second := add("first", 1), add("second", 1)
	other, guest := add("other", 2), add("guest", types.ZeroUid)

	server := rpc.NewServer()
	if err := server.Register(globals.cluster); err != nil {
		t.Fatal(err)
	}
	clientConn, serverConn := net.Pipe()
	go server.ServeConn(serverConn)
	node := &ClusterNode{name: "receiver", connected: true, endpoint: rpc.NewClient(clientConn)}
	defer node.endpoint.Close()
	sender := &Cluster{thisNodeName: "sender", nodes: map[string]*ClusterNode{node.name: node}}
	if err := sender.routeUserReq(&UserCacheReq{UserId: first.uid, Gone: true}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Session{first, second} {
		if globals.sessionStore.Get(s.sid) != nil || len(s.stop) != 1 {
			t.Errorf("deleted user's session %q was not evicted", s.sid)
		}
	}
	// Older nodes may omit the user ID from a deletion broadcast.
	var rejected bool
	if err := globals.cluster.UserCacheUpdate(&UserCacheReq{Gone: true}, &rejected); err != nil || !rejected {
		t.Errorf("expected rejection of a deletion without a user ID, got rejected=%v err=%v", rejected, err)
	}
	for _, s := range []*Session{other, guest} {
		if globals.sessionStore.Get(s.sid) != s || len(s.stop) != 0 {
			t.Errorf("unrelated session %q was affected", s.sid)
		}
	}
}
