package main

import (
	"net"
	"net/rpc"
	"sync"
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

func TestProxyCleanupBeforeReplacement(t *testing.T) {
	oldCluster, oldSessions := globals.cluster, globals.sessionStore
	t.Cleanup(func() { globals.cluster, globals.sessionStore = oldCluster, oldSessions })
	ring := ringhash.New(clusterHashReplicas, nil)
	ring.Add("master")
	node := &ClusterNode{name: "master", p2mSender: make(chan *ClusterReq, 4)}
	globals.cluster = &Cluster{ring: ring, thisNodeName: "proxy", nodes: map[string]*ClusterNode{"master": node}}
	h := &Hub{topics: &sync.Map{}}
	topic := &Topic{name: "grpTest", isProxy: true, exit: make(chan *shutDown, 1), done: make(chan struct{})}
	h.topicPut(topic.name, topic)
	// Delay the old proxy's exit handler until after a replacement join is queued.
	if err := h.topicUnreg(nil, topic.name, nil, nil, StopRehashing); err != nil {
		t.Fatal(err)
	}
	if err := globals.cluster.routeToTopicMaster(ProxyReqJoin, nil, topic.name, nil); err != nil {
		t.Fatal(err)
	}
	topic.runProxy(h)
	if len(node.p2mSender) != 2 || !(<-node.p2mSender).Gone || (<-node.p2mSender).ReqType != ProxyReqJoin {
		t.Fatal("expected exactly one cleanup before the replacement join")
	}

	// Late cleanup by the old writer must preserve the new session with the same ID.
	old := &Session{sid: "grpTest-proxy", proto: MULTIPLEX, stop: make(chan any, 1)}
	ss := &SessionStore{sessCache: map[string]*Session{old.sid: old}}
	globals.sessionStore = ss
	node.stopMultiplexingSession(old)
	if ss.Get(old.sid) != nil {
		t.Fatal("replacement join could reuse the stopped session")
	}
	next := &Session{sid: old.sid, proto: MULTIPLEX}
	ss.sessCache[next.sid] = next
	ss.Delete(old)
	if ss.Get(old.sid) != next {
		t.Fatal("old writer removed the replacement session")
	}
}
