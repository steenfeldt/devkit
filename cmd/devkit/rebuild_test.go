package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeLive is a repository whose previews are rendered by a stub: the web service builds an image
// and records the version it was rendered with, so a test can see which configuration was saved.
func fakeLive(t *testing.T) (r *gitRepo, version *string, calls *[]string) {
	r = newGitRepo(t)
	freshHistory(t)
	swap(t, &repository, func() (string, string, error) { return r.root, r.common, nil })
	swap(t, &assertOwner, noOwnerCheck)
	swap(t, &hook, func(string, projectConfig, string, []string) (bool, error) { return true, nil })
	v := "1"
	swap(t, &render, func(root string, cfg projectConfig, mode string, env []string, metadata map[string]string) (map[string]any, error) {
		labels := map[string]any{"devkit.web": "true"}
		for k, val := range metadata {
			labels[k] = val
		}
		return map[string]any{"services": map[string]any{"web": map[string]any{
			"labels": labels, "build": ".", "environment": map[string]any{"VERSION": v}}}}, nil
	})
	var c []string
	swap(t, &composeRun, func(_ string, args ...string) error { c = append(c, strings.Join(args, " ")); return nil })
	swap(t, &dockerContainers, withContainers())
	swap[io.Writer](t, &stdout, &bytes.Buffer{})
	t.Setenv("DEV_DOMAIN", "dev.example.com")
	return r, &v, &c
}

func savedVersion(t *testing.T, r *gitRepo) string {
	t.Helper()
	project, err := readCompose(filepath.Join(runDir(r.common, "demo-main"), "compose.json"))
	if err != nil {
		t.Fatal(err)
	}
	return str(object(asObject(object(project, "services")["web"]), "environment"), "VERSION")
}

func TestRebuildRendersAgainAndKeepsVolumes(t *testing.T) {
	r, version, calls := fakeLive(t)
	if err := rebuildPreview(); err == nil || !strings.Contains(err.Error(), "devkit live") {
		t.Fatalf("rebuild without a preview: %v", err)
	}
	if err := preparePreview("live", ""); err != nil {
		t.Fatal(err)
	}
	*version, *calls = "2", nil
	if err := preparePreview("live", ""); err != nil {
		t.Fatal(err)
	}
	if savedVersion(t, r) != "1" {
		t.Error("devkit live re-rendered an existing preview")
	}
	*calls = nil
	if err := rebuildPreview(); err != nil {
		t.Fatal(err)
	}
	if savedVersion(t, r) != "2" {
		t.Error("rebuild kept the old configuration")
	}
	if len(*calls) != 2 || (*calls)[0] != "build" || !strings.HasPrefix((*calls)[1], "up -d --wait") ||
		!strings.HasSuffix((*calls)[1], "--remove-orphans") {
		t.Errorf("rebuild ran compose %q", *calls)
	}
	for _, c := range *calls {
		if strings.Contains(c, "down") || strings.Contains(c, "--volumes") {
			t.Errorf("rebuild removed something: %q", c)
		}
	}
	events, _ := readHistory("demo-main", 1)
	if len(events) != 1 || events[0].Action != "rebuild" || !events[0].OK {
		t.Errorf("history %+v", events)
	}
}

func TestFailedRebuildKeepsTheSavedConfiguration(t *testing.T) {
	r, version, _ := fakeLive(t)
	if err := preparePreview("live", ""); err != nil {
		t.Fatal(err)
	}
	*version = "2"
	swap(t, &composeRun, func(_ string, args ...string) error {
		if args[0] == "build" {
			return errors.New("Dockerfile broken")
		}
		t.Errorf("compose %v after a failed build", args)
		return nil
	})
	if err := rebuildPreview(); err == nil {
		t.Fatal("rebuild succeeded with a failing build")
	}
	if savedVersion(t, r) != "1" {
		t.Error("a failed build replaced the saved configuration")
	}
}

func TestRebuildKeepsAnActiveSharesPublicURL(t *testing.T) {
	r, _, _ := fakeLive(t)
	if err := preparePreview("live", ""); err != nil {
		t.Fatal(err)
	}
	cloudflared := labelled(map[string]string{"devkit.service": "share", "devkit.preview": "demo-main",
		"devkit.share.url": "https://preview-demo-main.share.test"})
	swap(t, &dockerContainers, withContainers(cloudflared))
	if err := rebuildPreview(); err != nil {
		t.Fatal(err)
	}
	project, _ := readCompose(filepath.Join(runDir(r.common, "demo-main"), "compose.json"))
	env := object(asObject(object(project, "services")["web"]), "environment")
	if str(env, "DEVKIT_PUBLIC_URL") != "https://preview-demo-main.share.test" {
		t.Errorf("environment after rebuild: %v", env)
	}
}

func TestRenderingAPreviewAgainKeepsItsMediaPorts(t *testing.T) {
	fakeMediaHost(t)
	swap(t, &render, func(_ string, cfg projectConfig, _ string, env []string, _ map[string]string) (map[string]any, error) {
		services := map[string]any{"web": map[string]any{}}
		return map[string]any{"services": services}, exposeMedia(services, cfg.MediaPorts, env)
	})
	path := filepath.Join(t.TempDir(), "compose.json")
	other := filepath.Join(t.TempDir(), "compose.json")
	for _, p := range []string{path, other} {
		if _, err := savePreviewCompose(kit, mediaConfig(), "live", composeEnv(), nil, p); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.ReadFile(mediaLeasePath(path))
	// The running preview publishes its own ports; they must not count as taken.
	swap(t, &mediaPublishedPorts, func(string) (map[int]bool, error) {
		return map[int]bool{mediaPortFirst: true, mediaPortFirst + 1: true}, nil
	})
	if _, err := savePreviewCompose(kit, mediaConfig(), "live", composeEnv(), nil, path); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(mediaLeasePath(path))
	if string(before) != string(after) {
		t.Errorf("ports moved:\n%s\n%s", before, after)
	}
	// A newly declared port allocates afresh, clear of the other preview's ports.
	cfg := mediaConfig()
	cfg.MediaPorts = append(cfg.MediaPorts, mediaPort{Name: "turn", Service: "web", Protocol: "tcp"})
	if _, err := savePreviewCompose(kit, cfg, "live", composeEnv(), nil, path); err != nil {
		t.Fatal(err)
	}
	leases, _ := loadMediaLeases()
	seen := map[int]bool{}
	for _, lease := range leases {
		for _, p := range lease.Ports {
			if seen[p] {
				t.Fatalf("duplicate allocation %d", p)
			}
			seen[p] = true
		}
	}
}

func TestLogsReadTheLivePreviewEvenWhenStopped(t *testing.T) {
	r, _, _ := fakeLive(t)
	if err := preparePreview("live", ""); err != nil {
		t.Fatal(err)
	}
	stopped := webContainer("web", false, "", true)
	stopped.Config.Labels["devkit.preview"] = "demo-main"
	stopped.ID = "c0ffee"
	db := webContainer("db", false, "", false)
	db.Config.Labels["devkit.preview"] = "demo-main"
	swap(t, &dockerContainers, withContainers(stopped, db))
	var ran [][]string
	real := runCommand
	swap(t, &runCommand, func(args []string, o runOpts) (string, error) {
		if args[0] != "docker" {
			return real(args, o)
		}
		ran = append(ran, args)
		return "", nil
	})
	if _, err := dispatch([]string{"logs", "--tail", "50", "--since", "10m"}); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatch([]string{"logs", "--preview", "demo-main", "-s", "db", "--tail=all", "-f"}); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"docker", "logs", "--tail", "50", "--since", "10m", "c0ffee"},
		{"docker", "logs", "--tail", "all", "--follow", "db"}}
	if len(ran) != 2 || !slices.Equal(ran[0], want[0]) || !slices.Equal(ran[1], want[1]) {
		t.Errorf("ran %q", ran)
	}
	for _, args := range [][]string{{"logs", "--tail", "0"}, {"logs", "--tail", "x"}, {"logs", "--since", "-1h"},
		{"logs", "--since", "1h;rm"}, {"logs", "--preview", "../x"}} {
		if _, err := dispatch(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	os.RemoveAll(runDir(r.common, "demo-main"))
	if _, err := dispatch([]string{"logs"}); err == nil || !strings.Contains(err.Error(), "no live preview") {
		t.Errorf("logs without a preview: %v", err)
	}
}

func TestListingsPrintJSON(t *testing.T) {
	freshHistory(t)
	web := webContainer("web", true, "healthy", true)
	for k, v := range map[string]string{"devkit.preview": "demo-main-abc1234", "devkit.mode": "review",
		"devkit.commit": sampleCommit, "devkit.url": "https://demo-main-abc1234.x"} {
		web.Config.Labels[k] = v
	}
	expires := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	cloudflared := labelled(map[string]string{"devkit.service": "share", "devkit.preview": "demo-main-abc1234",
		"devkit.share.url": "https://sso-1.share.test", "devkit.share.fixed": "true",
		"devkit.share.expires": expires.Format(time.RFC3339)})
	swap(t, &dockerContainers, withContainers(web, cloudflared))
	happened("review", "demo-main-abc1234", "built")
	happened("share", "demo-main-abc1234", "")

	run := func(args ...string) []map[string]any {
		t.Helper()
		var out bytes.Buffer
		swap[io.Writer](t, &stdout, &out)
		if _, err := dispatch(args); err != nil {
			t.Fatal(err)
		}
		var rows []map[string]any
		if err := json.Unmarshal(out.Bytes(), &rows); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
		return rows
	}
	ls := run("ls", "--json")
	if len(ls) != 1 || ls[0]["preview"] != "demo-main-abc1234" || ls[0]["commit"] != sampleCommit ||
		ls[0]["status"] != "healthy" || ls[0]["project"] != "demo" {
		t.Errorf("ls %v", ls)
	}
	shares := run("shares", "--json")
	if len(shares) != 1 || shares[0]["url"] != "https://sso-1.share.test" || shares[0]["fixed"] != true ||
		shares[0]["expires"] != "2026-12-01T18:00:00Z" {
		t.Errorf("shares %v", shares)
	}
	history := run("history", "--json", "demo-main-abc1234")
	if len(history) != 2 || history[0]["action"] != "review" || history[1]["action"] != "share" {
		t.Errorf("history %v", history)
	}
	if empty := run("history", "--json", "nothing-here"); empty == nil || len(empty) != 0 {
		t.Errorf("empty history %v", empty)
	}
}
