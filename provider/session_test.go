package provider

import (
	"testing"
	"testing/synctest"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

// A kept session holds the member's cookies. It must not outlive its use, or
// a disconnected account's cookies stay in memory until the plugin stops.
func TestIdleSessionsAreForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := New(Options{BaseURL: "http://127.0.0.1"})
		creds := credentials{username: "samplemember", session: letterboxd.Session{Remember: "remember-1"}}
		authCtx := authenticated(creds)
		idle := func() int {
			synctest.Wait()
			p.mu.Lock()
			defer p.mu.Unlock()
			return len(p.idle)
		}

		sess, fault := p.openSession(authCtx)
		if fault != nil {
			t.Fatal(fault)
		}
		p.keep(sess)
		time.Sleep(sessionTTL - time.Minute)
		if idle() != 1 {
			t.Fatal("the session was forgotten while it could still be used")
		}
		// Using it again does not extend its life.
		again, _ := p.openSession(authCtx)
		if again != sess {
			t.Fatal("the session was not reused")
		}
		p.keep(again)
		time.Sleep(time.Minute)
		if n := idle(); n != 0 {
			t.Fatalf("%d sessions kept after %s", n, sessionTTL)
		}

		// The timer of a replaced session leaves its successor alone.
		first, _ := p.openSession(authCtx)
		p.keep(first)
		time.Sleep(sessionTTL / 2)
		second := &session{username: creds.username}
		if err := p.connect(second, creds.session); err != nil {
			t.Fatal(err)
		}
		p.keep(second)
		time.Sleep(sessionTTL / 2)
		if idle() != 1 {
			t.Fatal("the newer session was forgotten with the older one")
		}
		time.Sleep(sessionTTL / 2)
		if n := idle(); n != 0 {
			t.Fatalf("%d sessions kept after %s", n, sessionTTL)
		}
	})
}

func authenticated(creds credentials) *pluginv1.WatchSyncAuthenticatedContext {
	return &pluginv1.WatchSyncAuthenticatedContext{Credentials: creds.proto()}
}
