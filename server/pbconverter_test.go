package main

import (
	"testing"

	"github.com/tinode/chat/pbx"
)

func TestPbCliDeserializeEmptySetQuery(t *testing.T) {
	for name, query := range map[string]*pbx.SetQuery{
		"no query":    nil,
		"empty query": {},
		"empty sub":   {Sub: &pbx.SetSub{}},
		"unsupported": {Aux: map[string][]byte{"key": []byte(`"value"`)}},
	} {
		t.Run(name, func(t *testing.T) {
			msg := pbCliDeserialize(&pbx.ClientMsg{Message: &pbx.ClientMsg_Set{
				Set: &pbx.ClientSet{Id: "1", Topic: "me", Query: query},
			}})
			if msg.Set == nil || msg.Set.Id != "1" || msg.Set.Topic != "me" {
				t.Fatal("request was not converted", msg.Set)
			}
			if q := msg.Set.MsgSetQuery; q.Desc != nil || q.Sub != nil || q.Tags != nil || q.Cred != nil {
				t.Fatal("expected an empty query", q)
			}
		})
	}
}
