package main

import (
	"net/http"

	"minigw/coreapi"
)

func (s *server) machineHTTP(w http.ResponseWriter, r *req) int {
	c := coreapi.Context{Kind: coreapi.KindMachine, Encrypted: r.conn.sess != nil}
	if runOf(r) != nil {
		c.AgentPeer = true
	}
	if r.conn.loopback() && adminPeerCheckFn(r.conn) != nil {
		c.AgentPeer = true
	}
	q := apiRequest(w, r, r.URL.EscapedPath())
	q.Header = r.Header.Clone()
	return writeAPI(w, r.rid, s.api.Handle(r.Context(), c, q))
}
