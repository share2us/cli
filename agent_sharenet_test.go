// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	clicore "github.com/share2us/cli-core"
)

func sharenetServer(t *testing.T) *clicore.Client {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/sharenets", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"sharenets":[{"id":"net-1","name":"Butterpos"},{"id":"net-2","name":"Team ProDevOps"},{"id":"net-3","name":"acme.io"}]}`)
	})
	mux.HandleFunc("/v1/sharenets/net-1/projects", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"projects":[{"id":"p-api","sharenet_id":"net-1","name":"api"},{"id":"p-web","sharenet_id":"net-1","name":"web"},{"id":"p-locked","sharenet_id":"net-1","name":"locked"}]}`)
	})
	agents := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }
	}
	mux.HandleFunc("/v1/agent/projects/p-api/agents", agents(`{"agents":[{"agent_id":"agt_REVIEWER0000000000001","function":"reviewer","status":"available"},{"agent_id":"agt_DEPLOY000000000000001","function":"deployer","status":"available"}]}`))
	mux.HandleFunc("/v1/agent/projects/p-web/agents", agents(`{"agents":[{"agent_id":"agt_REVIEWER0000000000002","function":"reviewer","status":"available"}]}`))
	mux.HandleFunc("/v1/agent/projects/p-locked/agents", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"code":"forbidden","message":"not a member"}}`)
	})
	mux.HandleFunc("/v1/sharenets/net-2/projects", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"projects":[{"id":"p-oc","sharenet_id":"net-2","name":"core"}]}`)
	})
	mux.HandleFunc("/v1/sharenets/net-3/projects", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"projects":[{"id":"p-io","sharenet_id":"net-3","name":"web"}]}`)
	})
	mux.HandleFunc("/v1/agent/projects/p-oc/agents", agents(`{"agents":[{"agent_id":"agt_OC00000000000000001","function":"oc","status":"available"}]}`))
	mux.HandleFunc("/v1/agent/projects/p-io/agents", agents(`{"agents":[{"agent_id":"agt_IO00000000000000001","function":"bot","status":"available"}]}`))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return clicore.NewClient(srv.URL, "tok")
}

func TestResolveSharenetAddress(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	a := app{}
	c := sharenetServer(t)
	ctx := context.Background()

	if pid, agent, ok, err := a.resolveSharenetAddress(ctx, c, "butterpos.deployer"); err != nil || !ok || pid != "p-api" || agent != "deployer" {
		t.Fatalf("unique function: %q %q %v %v", pid, agent, ok, err)
	}
	if pid, _, ok, err := a.resolveSharenetAddress(ctx, c, "butterpos.web.reviewer"); err != nil || !ok || pid != "p-web" {
		t.Fatalf("with project: %q %v %v", pid, ok, err)
	}
	if _, _, ok, err := a.resolveSharenetAddress(ctx, c, "butterpos.reviewer"); !ok || err == nil || !strings.Contains(err.Error(), "butterpos.<project>.reviewer") {
		t.Fatalf("ambiguous should ask for the project: %v %v", ok, err)
	}
	if _, _, ok, err := a.resolveSharenetAddress(ctx, c, "butterpos.nobody"); !ok || err == nil {
		t.Fatalf("missing agent in a known sharenet: %v %v", ok, err)
	}
	if _, _, ok, _ := a.resolveSharenetAddress(ctx, c, "homelab-70"); ok {
		t.Fatal("a plain name was taken for a sharenet address")
	}
	if _, _, ok, _ := a.resolveSharenetAddress(ctx, c, "other.reviewer"); ok {
		t.Fatal("an unknown sharenet prefix must fall back to an ordinary name")
	}
}

func TestSharenetShowListsAgentsWithAddresses(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := sharenetServer(t)
	var out bytes.Buffer
	a := app{stdout: &out, stderr: &out}
	n, err := a.resolveSharenet(context.Background(), c, "BUTTERPOS")
	if err != nil || n.ID != "net-1" {
		t.Fatalf("resolve by name: %+v %v", n, err)
	}
	if _, err := a.resolveSharenet(context.Background(), c, "nope"); err == nil {
		t.Fatal("unknown sharenet resolved")
	}
}

func TestResolveSharenetAddressNamesWithSpacesAndDots(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	a := app{}
	c := sharenetServer(t)
	for _, tc := range []struct{ to, pid, agent string }{
		{"Team ProDevOps.oc", "p-oc", "oc"},
		{"team prodevops.core.oc", "p-oc", "oc"},
		{"net-2.oc", "p-oc", "oc"},
		{"acme.io.bot", "p-io", "bot"},
		{"ACME.io.web.bot", "p-io", "bot"},
		{"butterpos.deployer", "p-api", "deployer"},
	} {
		pid, agent, ok, err := a.resolveSharenetAddress(context.Background(), c, tc.to)
		if err != nil || !ok || pid != tc.pid || agent != tc.agent {
			t.Errorf("%q: %q %q %v %v", tc.to, pid, agent, ok, err)
		}
	}
	if _, _, ok, _ := a.resolveSharenetAddress(context.Background(), c, "acme.nope.x.y.bot"); ok {
		t.Error("too many parts must not resolve")
	}
}

func TestJoinAddressWords(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		start int
		want  string
		last  int
	}{
		{[]string{"--to", "Team", "ProDevOps.oc", "--prompt", "x"}, 1, "Team ProDevOps.oc", 2},
		{[]string{"--to", "solo", "--prompt", "x"}, 1, "solo", 1},
		{[]string{"--to"}, 1, "", 0},
		{[]string{"--to", "a", "b", "c"}, 1, "a b c", 3},
	} {
		got, last := joinAddressWords(tc.args, tc.start)
		if got != tc.want || last != tc.last {
			t.Errorf("%v: got %q,%d want %q,%d", tc.args, got, last, tc.want, tc.last)
		}
	}
}
