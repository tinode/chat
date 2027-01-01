package main

import (
	"net"
	"net/http"
	"net/rpc"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/tinode/chat/server/concurrency"
	"github.com/tinode/chat/server/ringhash"
	"github.com/tinode/chat/server/store"
	"github.com/tinode/chat/server/store/mock_store"
	"github.com/tinode/chat/server/store/types"
)

func TestStopTopicsForUserSkipsUnrelatedBusyTopics(t *testing.T) {
	uid, other := types.Uid(1), types.Uid(2)
	for _, name := range []string{other.UserId(), other.FndName(), other.SlfName(),
		other.P2PName(types.Uid(3)), "grpUnrelated", "sys"} {
		t.Run(name, func(t *testing.T) {
			hub := &Hub{topics: &sync.Map{}}
			// No event loop consumes requests: this models a topic blocked in a plugin.
			topic := &Topic{name: name, userDelete: make(chan *userDeleteReq), done: make(chan struct{})}
			topic.setOwner(other)
			hub.topicPut(name, topic)
			completed := make(chan bool, 1)
			returned := make(chan struct{})
			go func() {
				hub.stopTopicsForUser(uid, StopDeleted, completed)
				close(returned)
			}()
			defer func() { close(topic.done); <-returned }()
			select {
			case <-completed:
			case <-time.After(time.Second):
				t.Fatal("account deletion blocked by an unrelated topic")
			}
			if hub.topicGet(name) != topic || hub.numTopics.Load() != 1 {
				t.Fatal("unrelated topic was removed")
			}
		})
	}
}

func TestStopTopicsForUserWaitsForRelatedTopics(t *testing.T) {
	uid := types.Uid(1)
	for _, name := range []string{uid.UserId(), uid.FndName(), uid.SlfName(),
		uid.P2PName(types.Uid(2)), "grpOwned"} {
		t.Run(name, func(t *testing.T) {
			hub := &Hub{topics: &sync.Map{}}
			topic := &Topic{name: name, userDelete: make(chan *userDeleteReq), done: make(chan struct{})}
			topic.setOwner(uid)
			hub.topicPut(name, topic)
			completed := make(chan bool, 1)
			returned := make(chan struct{})
			go func() {
				hub.stopTopicsForUser(uid, StopDeleted, completed)
				close(returned)
			}()
			defer func() { close(topic.done); <-returned }()
			select {
			case request := <-topic.userDelete:
				if request.forUser != uid || request.reason != StopDeleted {
					t.Error("incorrect deletion request")
				}
				select {
				case <-completed:
					t.Error("deletion completed before topic cleanup")
				default:
				}
				request.done <- true
			case <-time.After(time.Second):
				t.Fatal("related topic did not receive deletion request")
			}
			select {
			case <-completed:
			case <-time.After(time.Second):
				t.Fatal("deletion did not complete after topic cleanup")
			}
		})
	}
}

func TestDeletionRoutingTracksOwnership(t *testing.T) {
	first, second := types.Uid(1), types.Uid(2)
	topic := &Topic{name: "grpOwned"}
	topic.setOwner(first)
	if !topic.mayDeleteForUser(first) || topic.mayDeleteForUser(second) {
		t.Fatal("initial owner not reflected in deletion routing")
	}
	topic.setOwner(second)
	if topic.mayDeleteForUser(first) || !topic.mayDeleteForUser(second) {
		t.Fatal("ownership transfer not reflected in deletion routing")
	}
}

func TestDeletionRoutingWaitsForGroupInitialization(t *testing.T) {
	for _, failed := range []bool{false, true} {
		uid := types.Uid(1)
		topic := &Topic{name: "grpLoading", initialized: make(chan struct{}), done: make(chan struct{})}
		result := make(chan bool, 1)
		go func() { result <- topic.mayDeleteForUser(uid) }()
		if failed {
			close(topic.done)
		} else {
			topic.setOwner(uid)
			close(topic.initialized)
		}
		select {
		case relevant := <-result:
			if relevant == failed {
				t.Fatalf("incorrect deletion routing after initialization (failed=%v)", failed)
			}
		case <-time.After(time.Second):
			t.Fatal("deletion routing did not resume after initialization")
		}
	}
}

func unregTestSession(sid string) *Session {
	return &Session{sid: sid, subs: make(map[string]*Subscription), send: make(chan any, 10), detach: make(chan string, 10)}
}

func unregTestRequest(sess *Session, name string, uid types.Uid) *ClientComMessage {
	return &ClientComMessage{
		Del:      &MsgClientDel{Topic: name, What: "topic"},
		Original: name,
		RcptTo:   name,
		AsUser:   uid.UserId(),
		sess:     sess,
		init:     true,
	}
}

func unregTestReply(t *testing.T, sess *Session) *ServerComMessage {
	t.Helper()
	select {
	case msg := <-sess.send:
		return msg.(*ServerComMessage)
	default:
		t.Fatal("no reply")
		return nil
	}
}

func TestTopicUnregForwardsWithoutDeleting(t *testing.T) {
	owner := types.Uid(1)
	p2p := owner.P2PName(types.Uid(2))
	// store.Topics is nil: an attempt to delete panics.
	for _, tc := range []struct {
		name    string
		isProxy bool
		uid     types.Uid
	}{
		{name: p2p, uid: types.Uid(3)},
		{name: "grpMaster", uid: types.Uid(3)},
		{name: "grpProxy", isProxy: true, uid: owner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := &Hub{topics: &sync.Map{}}
			topic := &Topic{name: tc.name, isProxy: tc.isProxy, meta: make(chan *ClientComMessage, 1)}
			topic.setOwner(owner)
			hub.topicPut(tc.name, topic)

			sess := unregTestSession("sid")
			msg := unregTestRequest(sess, tc.name, tc.uid)
			hub.topicUnreg(sess, tc.name, msg, nil, StopDeleted)
			if len(topic.meta) != 1 || len(sess.send) != 0 {
				t.Fatal("request was not forwarded to the topic")
			}
			// The queue is full now: the hub must not block.
			hub.topicUnreg(sess, tc.name, msg, nil, StopDeleted)
			if code := unregTestReply(t, sess).Ctrl.Code; code != http.StatusServiceUnavailable {
				t.Fatal("unexpected reply", code)
			}
		})
	}
}

func TestTopicUnregInactiveTopic(t *testing.T) {
	owner := types.Uid(1)
	hub := &Hub{topics: &sync.Map{}}
	topic := &Topic{name: "grpLoading", meta: make(chan *ClientComMessage, 1)}
	topic.setOwner(owner)
	topic.markPaused(true)
	hub.topicPut(topic.name, topic)

	sess := unregTestSession("sid")
	hub.topicUnreg(sess, topic.name, unregTestRequest(sess, topic.name, owner), nil, StopDeleted)
	if code := unregTestReply(t, sess).Ctrl.Code; code != http.StatusServiceUnavailable {
		t.Fatal("unexpected reply", code)
	}
	if len(topic.meta) != 0 || hub.topicGet(topic.name) != topic {
		t.Fatal("inactive topic was changed")
	}
}

func TestTopicUnregRequestedByTopic(t *testing.T) {
	name := types.Uid(1).P2PName(types.Uid(2))
	ctrl := gomock.NewController(t)
	topics := mock_store.NewMockTopicsPersistenceInterface(ctrl)
	store.Topics = topics
	defer func() { store.Topics = nil }()

	hub := &Hub{topics: &sync.Map{}}
	topic := &Topic{name: name, cat: types.TopicCatP2P, exit: make(chan *shutDown, 1)}
	hub.topicPut(name, topic)

	// The request of a previous instance of the topic is ignored.
	if err := hub.topicUnreg(nil, name, nil, &Topic{name: name}, StopDeleted); err != nil {
		t.Fatal(err)
	}
	if hub.topicGet(name) != topic || topic.isInactive() || len(topic.exit) != 0 {
		t.Fatal("stale request changed the topic")
	}

	topics.EXPECT().Delete(name, false, true).Return(nil)
	topic.markPaused(true)
	sess := unregTestSession("sid")
	msg := unregTestRequest(sess, name, types.Uid(1))
	if err := hub.topicUnreg(sess, name, msg, topic, StopDeleted); err != nil {
		t.Fatal(err)
	}
	if code := unregTestReply(t, sess).Ctrl.Code; code != http.StatusOK {
		t.Fatal("unexpected reply", code)
	}
	if hub.topicGet(name) != nil {
		t.Fatal("topic was not removed")
	}
	if sd := <-topic.exit; sd.reason != StopDeleted || sd.skipSid != "sid" {
		t.Fatal("incorrect shutdown request", sd)
	}
}

func TestOfflineP2PDeletion(t *testing.T) {
	first, second := types.Uid(1), types.Uid(2)
	name := first.P2PName(second)
	ctrl := gomock.NewController(t)
	topics := mock_store.NewMockTopicsPersistenceInterface(ctrl)
	subs := mock_store.NewMockSubsPersistenceInterface(ctrl)
	oldTopics, oldSubs, oldHub := store.Topics, store.Subs, globals.hub
	t.Cleanup(func() { store.Topics, store.Subs, globals.hub = oldTopics, oldSubs, oldHub })
	store.Topics, store.Subs = topics, subs
	globals.hub = &Hub{topics: &sync.Map{}, routeSrv: make(chan *ServerComMessage, 4)}

	both := []types.Subscription{{User: first.String()}, {User: second.String()}}
	gomock.InOrder(
		topics.EXPECT().GetSubs(name, nil).Return(both, nil),
		subs.EXPECT().Delete(name, first).Return(nil),
		topics.EXPECT().GetSubs(name, nil).Return(both[1:], nil),
		topics.EXPECT().GetSubs(name, nil).Return(both[1:], nil),
		topics.EXPECT().Delete(name, false, true).Return(nil),
	)
	remove := func(uid, peer types.Uid, want int, evicted types.Uid) {
		t.Helper()
		sess := unregTestSession(uid.String())
		msg := unregTestRequest(sess, peer.UserId(), uid)
		msg.RcptTo = name
		if err := globals.hub.topicUnreg(sess, name, msg, nil, StopDeleted); err != nil {
			t.Fatal(err)
		}
		reply := unregTestReply(t, sess)
		if reply.Ctrl.Code != want {
			t.Fatalf("delete by %v returned %d, want %d", uid, reply.Ctrl.Code, want)
		}
		if !reply.evict || reply.uid != evicted {
			t.Fatalf("delete by %v evicts %v, want %v", uid, reply.uid, evicted)
		}
	}
	remove(first, second, http.StatusOK, first)
	remove(first, second, http.StatusNotModified, first) // A retry must leave the other user's history intact.
	// The default hard=false must still remove the topic. Zero uid: the topic is gone.
	remove(second, first, http.StatusOK, types.ZeroUid)
}

func TestOfflineP2PDeleteRoutesToMaster(t *testing.T) {
	oldHub, oldCluster, oldSessions := globals.hub, globals.cluster, globals.sessionStore
	t.Cleanup(func() { globals.hub, globals.cluster, globals.sessionStore = oldHub, oldCluster, oldSessions })
	first, second := types.Uid(1), types.Uid(2)
	name := first.P2PName(second)
	sess := unregTestSession("remote")
	globals.sessionStore = &SessionStore{sessCache: map[string]*Session{sess.sid: sess}}
	ring := ringhash.New(clusterHashReplicas, nil)
	ring.Add("one", "two")
	master, remote := "one", "two"
	if ring.Get(name) == remote {
		master, remote = remote, master
	}
	outbound := &ClusterNode{p2mSender: make(chan *ClusterReq, 1)}
	globals.cluster = &Cluster{ring: ring, thisNodeName: remote, nodes: map[string]*ClusterNode{master: outbound}}
	globals.hub = &Hub{topics: &sync.Map{}, unreg: make(chan *topicUnreg, 1), routeSrv: make(chan *ServerComMessage, 1)}
	sess.del(unregTestRequest(sess, second.UserId(), first))
	if len(globals.hub.unreg) != 1 {
		t.Fatal("delete did not reach the local hub")
	}
	del := <-globals.hub.unreg
	if err := globals.hub.topicUnreg(sess, del.rcptTo, del.pkt, nil, StopDeleted); err != nil {
		t.Fatal(err)
	}
	if len(outbound.p2mSender) != 1 || len(sess.send) != 0 {
		t.Fatal("expected forwarding without a local reply")
	}

	// Deliver the request to the owning hub. Use an in-memory RPC connection
	// to check that the reply reaches the session without a proxy topic.
	client, server := net.Pipe()
	node := &ClusterNode{endpoint: rpc.NewClient(client), connected: true, rpcDone: make(chan *rpc.Call, 1)}
	defer node.endpoint.Close()
	globals.cluster = &Cluster{ring: ring, thisNodeName: master, nodes: map[string]*ClusterNode{remote: node},
		proxyEventQueue: concurrency.NewGoRoutinePool(1)}
	defer globals.cluster.proxyEventQueue.Stop()
	rpcServer := rpc.NewServer()
	if err := rpcServer.Register(globals.cluster); err != nil {
		t.Fatal(err)
	}
	go rpcServer.ServeConn(server)
	var rejected bool
	if err := node.endpoint.Call("Cluster.TopicMaster", <-outbound.p2mSender, &rejected); err != nil || rejected {
		t.Fatalf("master rejected deletion: %v", err)
	}
	if len(globals.hub.unreg) != 1 || len(globals.sessionStore.sessCache) != 1 {
		t.Fatal("expected a hub request without a persistent multiplexing session")
	}
	req := <-globals.hub.unreg
	if !req.del || req.rcptTo != name || req.pkt.AsUser != first.UserId() || !req.pkt.init {
		t.Fatal("incorrect deletion request")
	}
	oldTopics := store.Topics
	t.Cleanup(func() { store.Topics = oldTopics })
	topics := mock_store.NewMockTopicsPersistenceInterface(gomock.NewController(t))
	store.Topics = topics
	topics.EXPECT().GetSubs(name, nil).Return([]types.Subscription{{User: first.String()}}, nil)
	topics.EXPECT().Delete(name, false, true).Return(nil)
	if err := globals.hub.topicUnreg(req.sess, req.rcptTo, req.pkt, nil, StopDeleted); err != nil {
		t.Fatal(err)
	}
	select {
	case call := <-node.rpcDone:
		if call.Error != nil {
			t.Fatal(call.Error)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the reply")
	}
	if reply := unregTestReply(t, sess); reply.Ctrl.Code != http.StatusOK || reply.Ctrl.Topic != second.UserId() {
		t.Fatal("incorrect reply", reply)
	}
}

func TestLeaveUnloadedTopicFromProxy(t *testing.T) {
	oldHub, oldCluster, oldSessions, oldSubs, oldTopics :=
		globals.hub, globals.cluster, globals.sessionStore, store.Subs, store.Topics
	t.Cleanup(func() {
		globals.hub, globals.cluster, globals.sessionStore = oldHub, oldCluster, oldSessions
		store.Subs, store.Topics = oldSubs, oldTopics
	})
	ctrl := gomock.NewController(t)
	topics := mock_store.NewMockTopicsPersistenceInterface(ctrl)
	subs := mock_store.NewMockSubsPersistenceInterface(ctrl)
	store.Topics, store.Subs = topics, subs

	owner, member := types.Uid(1), types.Uid(2)
	const name = "grpTest"
	ring := ringhash.New(clusterHashReplicas, nil)
	ring.Add("one")
	node := &ClusterNode{name: "two", msess: map[string]struct{}{}}
	globals.cluster = &Cluster{ring: ring, thisNodeName: "one", nodes: map[string]*ClusterNode{"two": node}}
	// The multiplexing session: replies end up in its queue.
	msess := unregTestSession(name + "-two")
	msess.proto = MULTIPLEX
	globals.sessionStore = &SessionStore{sessCache: map[string]*Session{msess.sid: msess}}
	globals.hub = &Hub{topics: &sync.Map{}, unreg: make(chan *topicUnreg, 1), routeSrv: make(chan *ServerComMessage, 4)}

	leave := func(uid types.Uid, unsub bool) {
		t.Helper()
		var rejected bool
		if err := globals.cluster.TopicMaster(&ClusterReq{
			Node:      "two",
			Signature: ring.Signature(),
			ReqType:   ProxyReqLeave,
			RcptTo:    name,
			CliMsg: &ClientComMessage{Id: "1", AsUser: uid.UserId(), Original: name, RcptTo: name,
				Leave: &MsgClientLeave{Unsub: unsub}, Timestamp: types.TimeNow()},
			Sess: &ClusterSess{Sid: "remote", Uid: uid},
		}, &rejected); err != nil || rejected {
			t.Fatal("master rejected the request", err)
		}
	}
	reply := func(code int) *ServerComMessage {
		t.Helper()
		msg := unregTestReply(t, msess)
		if msg.Ctrl.Code != code {
			t.Fatalf("returned %d, want %d", msg.Ctrl.Code, code)
		}
		return msg
	}

	leave(member, false)
	reply(http.StatusOK)
	if len(globals.hub.unreg) != 0 {
		t.Fatal("plain leave must not reach the hub")
	}

	// A proxy can still be forwarding requests before it processes a master change.
	remove := func(what string) {
		t.Helper()
		msg := unregTestRequest(nil, name, owner)
		msg.Del.What, msg.Del.User = what, member.UserId()
		msg.MetaWhat = parseMsgClientDel(what)
		var rejected bool
		if err := globals.cluster.TopicMaster(&ClusterReq{
			Node: "two", Signature: ring.Signature(), ReqType: ProxyReqMeta, RcptTo: name,
			CliMsg: msg, Sess: &ClusterSess{Sid: "remote", Uid: owner},
		}, &rejected); err != nil || rejected {
			t.Fatal("master rejected the request", err)
		}
	}
	remove("sub")
	if reply(http.StatusConflict).evict || len(globals.hub.unreg) != 0 {
		t.Fatal("an unattached admin must not remove a subscription")
	}
	remove("topic")
	if len(globals.hub.unreg) != 1 {
		t.Fatal("topic deletion did not reach the hub")
	}
	del := <-globals.hub.unreg
	topics.EXPECT().GetSubs(name, nil).Return(nil, nil)
	if err := globals.hub.topicUnreg(del.sess, del.rcptTo, del.pkt, nil, StopDeleted); err != nil {
		t.Fatal(err)
	}
	if msg := reply(http.StatusNotModified); !msg.evict || !msg.uid.IsZero() {
		t.Fatal("already deleted topic must detach all proxy sessions")
	}

	unsubscribe := func(uid types.Uid) {
		t.Helper()
		leave(uid, true)
		req := <-globals.hub.unreg
		if err := globals.hub.topicUnreg(req.sess, req.rcptTo, req.pkt, nil, StopDeleted); err != nil {
			t.Fatal(err)
		}
	}
	both := []types.Subscription{
		{User: owner.String(), ModeWant: types.ModeCFull, ModeGiven: types.ModeCFull},
		{User: member.String(), ModeWant: types.ModeCPublic, ModeGiven: types.ModeCPublic},
	}
	topics.EXPECT().GetSubs(name, nil).Return(both, nil).Times(2)
	subs.EXPECT().Delete(name, member).Return(nil)

	// The owner cannot unsubscribe, and the topic must not be deleted.
	unsubscribe(owner)
	reply(http.StatusForbidden)
	unsubscribe(member)
	if msg := reply(http.StatusOK); !msg.evict || msg.uid != member {
		t.Fatal("proxy is not told to detach the user's sessions", msg.uid)
	}

	// The topic was loaded while the request was in the hub's queue.
	topic := &Topic{name: name, unreg: make(chan *ClientComMessage, 1)}
	leave(member, true)
	req := <-globals.hub.unreg
	globals.hub.topics.Store(name, topic)
	if err := globals.hub.topicUnreg(req.sess, req.rcptTo, req.pkt, nil, StopDeleted); err != nil {
		t.Fatal(err)
	}
	if len(topic.unreg) != 1 || <-topic.unreg != req.pkt {
		t.Fatal("request was not passed to the topic")
	}
}

func TestRehashUnloadsProxiesWithoutMaster(t *testing.T) {
	oldHub, oldCluster := globals.hub, globals.cluster
	t.Cleanup(func() { globals.hub, globals.cluster = oldHub, oldCluster })

	ring := ringhash.New(clusterHashReplicas, nil)
	ring.Add("one", "two", "three")
	nodes := map[string]*ClusterNode{
		"two":   {name: "two", p2mSender: make(chan *ClusterReq, 4)},
		"three": {name: "three", p2mSender: make(chan *ClusterReq, 4)},
	}
	globals.cluster = &Cluster{ring: ring, thisNodeName: "one", nodes: nodes}
	nameAt := func(node string, skip int) string {
		for i := 0; ; i++ {
			if name := "grp" + strconv.Itoa(i); ring.Get(name) == node {
				if skip == 0 {
					return name
				}
				skip--
			}
		}
	}
	// A remote node which does not master 'sys', to keep 'sys' out of the way.
	restarted, other := "two", "three"
	if ring.Get("sys") == restarted {
		restarted, other = other, restarted
	}

	h := &Hub{topics: &sync.Map{}, join: make(chan *ClientComMessage), rehash: make(chan string),
		unreg: make(chan *topicUnreg), shutdown: make(chan chan<- bool)}
	globals.hub = h
	// 'sys' has no goroutine: it's already done as far as the hub shutdown is concerned.
	sysDone := make(chan struct{})
	close(sysDone)
	h.topics.Store("sys", &Topic{name: "sys", isProxy: ring.Get("sys") != "one",
		masterNode: ring.Get("sys"), exit: make(chan *shutDown, 1), done: sysDone})

	uid := types.Uid(1)
	proxy := func(name, masterNode string) (*Topic, *Session) {
		sess := unregTestSession(name)
		sess.addSub(name, &Subscription{})
		topic := &Topic{name: name, xoriginal: name, cat: types.TopicCatGrp, isProxy: true, masterNode: masterNode,
			sessions: map[*Session]perSessionData{sess: {uid: uid}},
			exit:     make(chan *shutDown, 1), done: make(chan struct{})}
		h.topics.Store(name, topic)
		go topic.runProxy(h)
		return topic, sess
	}
	// Moved from one remote node to another.
	moved, movedSess := proxy(nameAt(other, 0), restarted)
	// The master node restarts.
	lost, lostSess := proxy(nameAt(restarted, 0), restarted)
	kept, keptSess := proxy(nameAt(other, 1), other)

	go h.run()

	check := func(topic *Topic, sess *Session, master string) {
		t.Helper()
		select {
		case <-topic.done:
		case <-time.After(time.Second):
			t.Fatal("proxy topic was not unloaded", topic.name)
		}
		if msg := unregTestReply(t, sess); msg.Pres == nil || msg.Pres.What != "term" || msg.Pres.Src != topic.name {
			t.Fatal("session is not told to subscribe again", topic.name)
		}
		if sess.getSub(topic.name) != nil || len(sess.detach) != 0 {
			t.Fatal("session is still attached", topic.name)
		}
		if req := <-nodes[master].p2mSender; !req.Gone || req.RcptTo != topic.name {
			t.Fatal("master is not told that the proxy is gone", topic.name)
		}
	}

	h.rehash <- ""
	check(moved, movedSess, other)
	if h.topicGet(lost.name) != lost || h.topicGet(kept.name) != kept {
		t.Fatal("proxy of a topic which did not move was unloaded")
	}

	h.rehash <- restarted
	check(lost, lostSess, restarted)
	if h.topicGet(kept.name) != kept || len(keptSess.send) != 0 {
		t.Fatal("proxy of another node's topic was unloaded")
	}

	// An internal request to load an already loaded topic must be ignored.
	h.join <- &ClientComMessage{RcptTo: "sys", Original: "sys"}
	h.rehash <- ""

	done := make(chan bool)
	h.shutdown <- done
	<-done
}

func TestClusterTrafficAfterShutdown(t *testing.T) {
	oldCluster := globals.cluster
	t.Cleanup(func() { globals.cluster = oldCluster })

	node := &ClusterNode{name: "two", done: make(chan bool, 1),
		rpcDone: make(chan *rpc.Call, 1), p2mSender: make(chan *ClusterReq, 4)}
	globals.cluster = &Cluster{thisNodeName: "one", nodes: map[string]*ClusterNode{"two": node},
		proxyEventQueue: concurrency.NewGoRoutinePool(1)}
	req := &ClusterReq{Node: "one", ReqType: ProxyReqLeave, RcptTo: "grpTest"}
	node.p2mSender <- req
	globals.cluster.shutdown()

	// A sender which got hold of the node before the shutdown.
	if err := node.proxyToMasterAsync(req); err != nil {
		t.Fatal(err)
	}
	// An RPC reply which arrives late.
	node.rpcDone <- &rpc.Call{}

	// Queued requests are processed without the cluster: {nil} stops the loop.
	node.p2mSender <- nil
	node.p2mSenderLoop()
	if len(node.p2mSender) != 0 {
		t.Fatal("requests were not processed")
	}
}

func TestReplyDelTopic(t *testing.T) {
	first, second, stranger := types.Uid(1), types.Uid(2), types.Uid(3)
	name := first.P2PName(second)
	globals.hub = &Hub{unreg: make(chan *topicUnreg, 1)}
	defer func() { globals.hub = nil }()

	topic := &Topic{name: name, cat: types.TopicCatP2P,
		perUser: map[types.Uid]perUserData{first: {}, second: {deleted: true}}}

	for _, uid := range []types.Uid{second, stranger} {
		sess := unregTestSession("sid")
		topic.replyDelTopic(sess, uid, unregTestRequest(sess, name, uid))
		if code := unregTestReply(t, sess).Ctrl.Code; code != http.StatusNotModified {
			t.Fatal("unexpected reply", code)
		}
		if len(globals.hub.unreg) != 0 || topic.isInactive() {
			t.Fatal("non-subscriber initiated deletion")
		}
	}

	sess := unregTestSession("sid")
	msg := unregTestRequest(sess, name, first)
	topic.replyDelTopic(sess, first, msg)
	req := <-globals.hub.unreg
	if !req.del || req.topic != topic || req.pkt != msg || req.sess != sess || !topic.isInactive() {
		t.Fatal("last subscriber did not initiate deletion", req)
	}

	// A paused topic rejects requests.
	topic.handleMeta(msg)
	if code := unregTestReply(t, sess).Ctrl.Code; code != http.StatusServiceUnavailable {
		t.Fatal("unexpected reply", code)
	}
}

func TestTopicTerminationNotifiesProxy(t *testing.T) {
	first, second := types.Uid(1), types.Uid(2)
	name := first.P2PName(second)
	msess := unregTestSession("msess")
	msess.proto = MULTIPLEX
	pending := unregTestSession("pending")
	sibling := unregTestSession("sibling")
	requester := unregTestSession("requester")
	topic := &Topic{
		name: name,
		cat:  types.TopicCatP2P,
		perUser: map[types.Uid]perUserData{
			first:  {topicName: second.UserId()},
			second: {topicName: first.UserId()},
		},
		// A background session: its user is not listed.
		sessions: map[*Session]perSessionData{msess: {}, sibling: {uid: first}, requester: {uid: first}},
		meta:     make(chan *ClientComMessage, 1),
	}
	topic.meta <- unregTestRequest(pending, name, first)

	topic.handleTopicTermination(&shutDown{reason: StopDeleted, skipSid: "requester"})

	evicted := map[types.Uid]bool{}
	for len(msess.send) > 0 {
		msg := unregTestReply(t, msess)
		if msg.Ctrl.Code != http.StatusResetContent || msg.SkipSid != "requester" || msg.AsUser != msg.uid.UserId() {
			t.Fatal("incorrect eviction notice", msg.describe())
		}
		evicted[msg.uid] = true
	}
	if len(evicted) != 2 || !evicted[first] || !evicted[second] {
		t.Fatal("not all users were evicted", evicted)
	}
	if len(msess.detach) != 1 {
		t.Fatal("session was not detached")
	}
	if code := unregTestReply(t, sibling).Ctrl.Code; code != http.StatusResetContent {
		t.Fatal("requester's other session was not notified", code)
	}
	if len(requester.send) != 0 || len(requester.detach) != 1 {
		t.Fatal("requesting session must be detached without a notice")
	}
	if code := unregTestReply(t, pending).Ctrl.Code; code != http.StatusServiceUnavailable {
		t.Fatal("unexpected reply to a pending request", code)
	}
}

func TestProxyEvictsSessionsOnOfflineDeletion(t *testing.T) {
	first, second := types.Uid(1), types.Uid(2)
	requester := unregTestSession("requester")
	sibling := unregTestSession("sibling")
	other := unregTestSession("other")
	oldSessions := globals.sessionStore
	t.Cleanup(func() { globals.sessionStore = oldSessions })
	globals.sessionStore = &SessionStore{sessCache: map[string]*Session{requester.sid: requester}}

	topic := &Topic{
		name:      "grpTest",
		xoriginal: "grpTest",
		cat:       types.TopicCatGrp,
		isProxy:   true,
		sessions: map[*Session]perSessionData{
			requester: {uid: first},
			sibling:   {uid: first},
			other:     {uid: second, isChanSub: true},
		},
	}
	for sess := range topic.sessions {
		sess.addSub(topic.name, &Subscription{})
	}
	killTimer := time.NewTimer(time.Hour)
	killTimer.Stop()
	respond := func(uid types.Uid) {
		topic.proxyMasterResponse(&ClusterResp{
			SrvMsg:      NoErr("1", "grpTest", time.Now()),
			OrigSid:     requester.sid,
			OrigReqType: ProxyReqMeta,
			Evict:       true,
			EvictUid:    uid,
		}, killTimer)
	}
	evicted := func(sess *Session, name string) {
		t.Helper()
		msg := unregTestReply(t, sess)
		if msg.Ctrl.Code != http.StatusResetContent || msg.Ctrl.Topic != name {
			t.Fatal("incorrect eviction notice", msg.describe())
		}
		if sess.getSub(topic.name) != nil || len(sess.detach) != 0 {
			t.Fatal("session was not detached", sess.sid)
		}
	}

	// One user unsubscribed.
	respond(first)
	evicted(sibling, "grpTest")
	if code := unregTestReply(t, requester).Ctrl.Code; code != http.StatusOK || len(requester.send) != 0 {
		t.Fatal("requester must get only the reply to the request", code)
	}
	if requester.getSub(topic.name) != nil || len(requester.detach) != 0 {
		t.Fatal("requester was not detached")
	}
	if len(topic.sessions) != 1 || len(other.send) != 0 || other.getSub(topic.name) == nil || len(other.detach) != 0 {
		t.Fatal("unrelated session was affected")
	}

	// The topic was deleted.
	respond(types.ZeroUid)
	evicted(other, "chnTest")
	if len(topic.sessions) != 0 {
		t.Fatal("sessions were not removed", topic.sessions)
	}
	if !killTimer.Stop() {
		t.Fatal("unload timer was not started")
	}
}

func TestHubShutdownWhileTopicIsLoading(t *testing.T) {
	for _, failed := range []bool{false, true} {
		ctrl := gomock.NewController(t)
		topics := mock_store.NewMockTopicsPersistenceInterface(ctrl)
		store.Topics = topics
		globals.shuttingDown = true

		hub := &Hub{topics: &sync.Map{}, shutdown: make(chan chan<- bool)}
		topic := &Topic{
			name:        "sys",
			xoriginal:   "sys",
			perUser:     make(map[types.Uid]perUserData),
			exit:        make(chan *shutDown, 1),
			done:        make(chan struct{}),
			initialized: make(chan struct{}),
		}
		topic.markPaused(true)
		hub.topicPut(topic.name, topic)

		loaded := make(chan struct{})
		topics.EXPECT().Get("sys").DoAndReturn(func(string) (*types.Topic, error) {
			<-loaded
			if failed {
				return nil, nil
			}
			return &types.Topic{}, nil
		})
		if !failed {
			topics.EXPECT().GetSubs("sys", nil).Return(nil, nil)
		}

		go hub.run()
		go topicInit(topic, &ClientComMessage{RcptTo: "sys", Original: "sys"}, hub)

		hubdone := make(chan bool, 1)
		hub.shutdown <- hubdone
		// Finish loading only after the hub has asked the topic to exit.
		for deadline := time.Now().Add(time.Second); len(topic.exit) == 0; {
			if time.Now().After(deadline) {
				t.Fatal("topic was not asked to exit")
			}
			time.Sleep(time.Millisecond)
		}
		close(loaded)

		select {
		case <-hubdone:
		case <-time.After(time.Second):
			t.Fatalf("hub shutdown hangs (failed=%v)", failed)
		}
		<-topic.initialized

		globals.shuttingDown = false
		store.Topics = nil
	}
}

func TestGroupDeletionEvictsBackgroundProxySessions(t *testing.T) {
	oldTopics, oldHub, oldCluster, oldSessions := store.Topics, globals.hub, globals.cluster, globals.sessionStore
	t.Cleanup(func() {
		store.Topics, globals.hub, globals.cluster, globals.sessionStore = oldTopics, oldHub, oldCluster, oldSessions
	})
	const name = "grpTest"
	topics := mock_store.NewMockTopicsPersistenceInterface(gomock.NewController(t))
	store.Topics = topics
	topics.EXPECT().UpdateSubCnt(name).Return(nil)
	globals.cluster = nil
	globals.hub = &Hub{topics: &sync.Map{}}
	globals.sessionStore = &SessionStore{sessCache: map[string]*Session{}}

	master := &Topic{name: name, cat: types.TopicCatGrp, sessions: map[*Session]perSessionData{}}
	proxy := &Topic{name: name, cat: types.TopicCatGrp, isProxy: true, sessions: map[*Session]perSessionData{}, proxy: make(chan *ClusterResp, 4)}
	globals.hub.topicPut(name, proxy)
	msess := unregTestSession("multi")
	msess.proto = MULTIPLEX
	requester, reader := unregTestSession("requester"), unregTestSession("reader")
	for i, sess := range []*Session{requester, reader} {
		sess.background = true
		uid := types.Uid(i + 1)
		master.addSession(&Session{multi: msess, background: true}, uid, i == 1)
		proxy.addSession(sess, uid, i == 1)
		sess.addSub(name, &Subscription{})
	}
	master.handleTopicTermination(&shutDown{reason: StopDeleted, skipSid: requester.sid})
	if len(msess.send) != 1 || len(msess.detach) != 1 {
		t.Fatal("expected a topic-wide eviction before detaching the multiplexing session")
	}

	// Send the notice through the cluster encoder and the receiving proxy.
	client, server := net.Pipe()
	node := &ClusterNode{endpoint: rpc.NewClient(client), connected: true, rpcDone: make(chan *rpc.Call, 1)}
	defer node.endpoint.Close()
	msess.clnode = node
	rpcServer := rpc.NewServer()
	if err := rpcServer.Register(&Cluster{}); err != nil {
		t.Fatal(err)
	}
	go rpcServer.ServeConn(server)
	msess.clusterWriteLoop(name)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	select {
	case resp := <-proxy.proxy:
		proxy.proxyMasterResponse(resp, timer)
	case <-time.After(time.Second):
		t.Fatal("missing proxy notification")
	}
	if len(proxy.sessions) != 0 || !timer.Stop() || requester.getSub(name) != nil || reader.getSub(name) != nil || len(requester.detach)+len(reader.detach) != 0 {
		t.Fatal("background sessions were not detached or unload timer was not started")
	}
	if len(requester.send) != 0 {
		t.Fatal("requester received a duplicate notice")
	}
	if msg := unregTestReply(t, reader); msg.Ctrl.Code != http.StatusResetContent || msg.Ctrl.Topic != "chnTest" {
		t.Fatal("incorrect channel eviction", msg)
	}
}

func TestUnattachedChannelUnsubscribeOnLoadedMaster(t *testing.T) {
	oldSubs, oldHub := store.Subs, globals.hub
	t.Cleanup(func() { store.Subs, globals.hub = oldSubs, oldHub })
	subs := mock_store.NewMockSubsPersistenceInterface(gomock.NewController(t))
	store.Subs = subs
	globals.hub = &Hub{routeSrv: make(chan *ServerComMessage, 10)}
	topic := &Topic{name: "grpTest", xoriginal: "grpTest", cat: types.TopicCatGrp, isChan: true, subCnt: 2}
	uid := types.Uid(42)
	multi := unregTestSession("chnTest-node")
	multi.proto = MULTIPLEX
	s := &Session{sid: "remote", proto: PROXY, multi: multi}
	msg := unregTestRequest(s, "chnTest", uid)
	msg.Del, msg.Leave, msg.RcptTo = nil, &MsgClientLeave{Unsub: true}, topic.name
	for _, tc := range []struct {
		err  error
		code int
	}{{nil, http.StatusOK}, {types.ErrNotFound, http.StatusNotModified}} {
		subs.EXPECT().Delete(msg.Original, uid).Return(tc.err)
		topic.handleLeaveRequest(msg, s)
		reply := unregTestReply(t, multi)
		if reply.Ctrl.Code != tc.code || !reply.evict || reply.uid != uid || topic.subCnt != 1 {
			t.Fatalf("incorrect unsubscribe response: %+v count=%d", reply, topic.subCnt)
		}
	}
}
