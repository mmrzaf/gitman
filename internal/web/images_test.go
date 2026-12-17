package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/ci"
)

func TestImagesPageShowsInventoryMissingCacheAndTabs(t *testing.T) {
	app, database, _, admin := setupApp(t)
	signIn(t, database, admin, "lead", true)
	ctx := t.Context()
	for _, query := range []string{
		`INSERT INTO repos (id, name) VALUES ('r1', 'app')`,
		`INSERT INTO refs (repo_id, kind, name, commit_hash) VALUES ('r1', 'branch', 'main', 'abc')`,
		`INSERT INTO ref_rules (id, repo_id, kind, pattern, run_on_push) VALUES ('rule1', 'r1', 'branch', 'main', true)`,
		`INSERT INTO workers (id, hostname, engine_id, ready, readiness_at, heartbeat_at)
		 VALUES ('w1', 'host', 'engine-1', true, now(), now())`,
	} {
		if _, err := database.Pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.Pool.Exec(ctx, `
		INSERT INTO runs (id, repo_id, number, commit_hash, trigger, status, ref_kind, ref_name, pipeline)
		VALUES ('run1', 'r1', 1, 'abc', 'push', 'queued', 'branch', 'main', $1)
	`, []byte("image: alpine:3.20\nimages:\n  app: {keep: 1}\nsteps:\n  - name: build\n    run: echo hi\n")); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := app.ci.PublishInventory(ctx, ci.HostInventory{
		EngineID: "engine-1", WorkerID: "w1", Hostname: "host",
		Images: []ci.InventoryImage{
			{Repository: "app", NormalizedRepository: "docker.io/library/app", Tag: "new", ID: "sha256:new", Size: 10, Created: now},
			{Repository: "app", NormalizedRepository: "docker.io/library/app", Tag: "old", ID: "sha256:old", Size: 10, Created: now.Add(-time.Hour)},
			{Repository: "alpine", NormalizedRepository: "docker.io/library/alpine", Tag: "3.20", ID: "sha256:alpine", Size: 5, Created: now},
			{Repository: "busybox", NormalizedRepository: "docker.io/library/busybox", Tag: "1", ID: "sha256:busybox", Size: 3, Created: now},
		},
		CacheSize: 4 << 30, CacheReclaimable: 1 << 30,
		Cache: ci.ImageCachePolicy{KeepGiB: 3, OlderThanHours: 168},
	}); err != nil {
		t.Fatal(err)
	}
	operation, _, err := app.ci.QueueImagePrune(ctx, "engine-1", "")
	if err != nil || operation == "" {
		t.Fatalf("QueueImagePrune = %q, %v", operation, err)
	}

	resp, body := admin.do(http.MethodGet, "/workers", nil, nil)
	expect(t, resp, body, http.StatusOK, "Workers", "Missing on this host", "alpine:3.20", "app run #1",
		"Build cache", "4.0 GiB", "Over cap", "app:old", "prunable",
		"Required by pipelines", "Built by pipelines", "Other images", "Review prune plan", "busybox:1", "not declared")
	if !strings.Contains(body, `href="/workers?plan=engine-1#plan"`) {
		t.Error("the dry-run plan link is missing")
	}

	resp, body = admin.do(http.MethodGet, "/operations", nil, nil)
	expect(t, resp, body, http.StatusOK, "Image operations", "Prune images", `<span title="engine-1">host</span>`, "pending")
	if strings.Contains(body, "image.prune") {
		t.Error("the operations page shows an operation's internal kind")
	}

	resp, body = admin.do(http.MethodGet, "/workers", nil, nil)
	expect(t, resp, body, http.StatusOK, "Recent image operations", "Prune images", "pending")

	resp, body = admin.do(http.MethodGet, "/workers?plan=engine-1", nil, nil)
	expect(t, resp, body, http.StatusOK, "Prune plan for host", "This would remove", "app:old", "Prune these images", "within the newest 1 tags", `name="target" value="app:old|sha256:old"`)
	if start := strings.Index(body, "This would remove"); start >= 0 {
		section := body[start:]
		if end := strings.Index(section, "protected or undeclared"); end >= 0 {
			section = section[:end]
		}
		if strings.Contains(section, "app:new") {
			t.Error("an image within keep appeared in the removal list")
		}
	}

	if _, err := database.Pool.Exec(ctx, `UPDATE image_hosts SET collected_at = now() - interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	resp, body = admin.do(http.MethodGet, "/workers", nil, nil)
	expect(t, resp, body, http.StatusOK, "Inventory stale")
}

func TestImagesActionsRequireAdminAndQueueWork(t *testing.T) {
	_, database, _, admin := setupApp(t)
	signIn(t, database, admin, "lead", true)
	member := newBrowser(t, admin.server)
	signIn(t, database, member, "member", false)
	signedOut := newBrowser(t, admin.server)

	if err := ci.NewService(database).PublishInventory(t.Context(), ci.HostInventory{
		EngineID: "engine-1", Hostname: "host",
		Images: []ci.InventoryImage{{Repository: "app", NormalizedRepository: "docker.io/library/app", Tag: "1", ID: "sha256:1", Size: 10, Created: time.Now()}},
		Cache:  ci.ImageCachePolicy{KeepGiB: 3, OlderThanHours: 168},
	}); err != nil {
		t.Fatal(err)
	}

	for _, who := range []struct {
		name string
		b    *browser
	}{
		{"member", member},
		{"signed out", signedOut},
	} {
		resp, body := who.b.do(http.MethodGet, "/workers", nil, nil)
		if who.name == "member" {
			expect(t, resp, body, http.StatusForbidden, "Only admins")
		} else if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("signed-out images = %d", resp.StatusCode)
		}
		resp, body = who.b.do(http.MethodPost, "/images/cache-prune", url.Values{"host": {"engine-1"}}, nil)
		if who.name == "member" {
			expect(t, resp, body, http.StatusForbidden, "Only admins")
		} else if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
			t.Fatalf("signed-out action = %d %q", resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	resp, _ := admin.do(http.MethodPost, "/images/cache-prune", url.Values{"host": {"engine-1"}}, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site action = %d", resp.StatusCode)
	}

	resp, _ = admin.do(http.MethodPost, "/images/cache-prune", url.Values{"host": {"engine-1"}}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/workers" {
		t.Fatalf("cache prune = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	var kind string
	if err := database.Pool.QueryRow(t.Context(), `SELECT kind FROM repository_operations ORDER BY created_at DESC LIMIT 1`).Scan(&kind); err != nil || kind != "cache.prune" {
		t.Fatalf("queued operation = %q, %v", kind, err)
	}

	resp, _ = admin.do(http.MethodPost, "/images/remove", url.Values{"host": {"engine-1"}, "image": {"app:1"}}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("remove = %d", resp.StatusCode)
	}
	if err := database.Pool.QueryRow(t.Context(), `SELECT kind FROM repository_operations ORDER BY created_at DESC LIMIT 1`).Scan(&kind); err != nil || kind != "image.remove" {
		t.Fatalf("removal operation = %q, %v", kind, err)
	}

	resp, _ = admin.do(http.MethodPost, "/images/prune", url.Values{"host": {"engine-1"}}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/workers" {
		t.Fatalf("prune redirect = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestImagesPageDisablesActionsWhenFactsAreIncomplete(t *testing.T) {
	app, database, _, admin := setupApp(t)
	signIn(t, database, admin, "lead", true)
	ctx := t.Context()
	for _, query := range []string{
		`INSERT INTO repos (id, name) VALUES ('r1', 'app')`,
		`INSERT INTO refs (repo_id, kind, name, commit_hash) VALUES ('r1', 'branch', 'main', 'abc')`,
		`INSERT INTO ref_rules (id, repo_id, kind, pattern, run_on_push) VALUES ('rule1', 'r1', 'branch', 'main', true)`,
		`INSERT INTO workers (id, hostname, engine_id, ready, readiness_at, heartbeat_at)
		 VALUES ('w1', 'host', 'engine-1', true, now(), now())`,
	} {
		if _, err := database.Pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	for id, run := range map[string]struct {
		number   int
		pipeline string
	}{
		"run1": {1, "image: alpine:3.20\nimages:\n  app: {keep: 1}\nsteps:\n  - name: build\n    run: echo hi\n"},
		"run2": {2, "image: ["},
	} {
		if _, err := database.Pool.Exec(ctx, `
			INSERT INTO runs (id, repo_id, number, commit_hash, trigger, status, ref_kind, ref_name, pipeline)
			VALUES ($1, 'r1', $2, 'abc', 'push', 'queued', 'branch', 'main', $3)
		`, id, run.number, []byte(run.pipeline)); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.ci.PublishInventory(ctx, ci.HostInventory{
		EngineID: "engine-1", WorkerID: "w1", Hostname: "host",
		Images: []ci.InventoryImage{{Repository: "app", NormalizedRepository: "docker.io/library/app", Tag: "old", ID: "sha256:old", Size: 10, Created: time.Now().Add(-time.Hour)}},
		Cache:  ci.ImageCachePolicy{KeepGiB: 3, OlderThanHours: 168},
	}); err != nil {
		t.Fatal(err)
	}

	resp, body := admin.do(http.MethodGet, "/workers", nil, nil)
	expect(t, resp, body, http.StatusOK, "image facts are incomplete", "app:old")
	if strings.Contains(body, `action="/images/remove"`) {
		t.Error("the page offered an image removal with incomplete facts")
	}
	if strings.Contains(body, `href="/workers?plan=engine-1#plan"`) {
		t.Error("the page offered a prune plan with incomplete facts")
	}
	if !strings.Contains(body, `action="/images/cache-prune"`) {
		t.Error("the page hid the cache prune action with incomplete image facts")
	}
}

// The build cache tile counts every host's cache and says whether it is
// trimmed, as each host is.
func TestWorkersCacheTileCountsEveryHost(t *testing.T) {
	app, database, _, admin := setupApp(t)
	signIn(t, database, admin, "lead", true)
	tile := func() string {
		t.Helper()
		resp, body := admin.do(http.MethodGet, "/workers", nil, nil)
		expect(t, resp, body, http.StatusOK)
		start := strings.Index(body, `<span class="tile-label">Build cache</span>`)
		if start < 0 {
			t.Fatal("no build cache tile")
		}
		return body[start : start+strings.Index(body[start:], "</li>")]
	}
	if got := tile(); !strings.Contains(got, "No inventory yet") {
		t.Fatalf("tile with no host:\n%s", got)
	}

	gib := int64(1) << 30
	if err := app.ci.PublishInventory(t.Context(), ci.HostInventory{
		EngineID: "engine-off", Hostname: "build-off", CacheSize: 8 * gib, CacheDisabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if got := tile(); !strings.Contains(got, "8.0 GiB") || strings.Contains(got, "tile-of") || !strings.Contains(got, "Automatic trimming is off") {
		t.Fatalf("tile with trimming off:\n%s", got)
	}

	if err := app.ci.PublishInventory(t.Context(), ci.HostInventory{
		EngineID: "engine-on", Hostname: "build-on", CacheSize: 2 * gib,
		Cache: ci.ImageCachePolicy{KeepGiB: 10, OlderThanHours: 168},
	}); err != nil {
		t.Fatal(err)
	}
	if got := tile(); !strings.Contains(got, "10.0 GiB") || strings.Contains(got, "tile-of") || !strings.Contains(got, "Trimmed automatically on 1 of 2 hosts") {
		t.Fatalf("tile with one host of two trimming:\n%s", got)
	}
}
