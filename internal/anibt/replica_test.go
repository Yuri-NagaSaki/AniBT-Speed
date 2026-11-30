package anibt

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReplicaPressureRequiresHighWaterAndHoldsUntilLowWater(t *testing.T) {
	for _, v := range []struct {
		used             float64
		previously, want bool
	}{
		{84.99, false, false}, {85, false, true}, {84, true, true}, {80.001, true, true}, {80, true, false}, {10, false, false},
	} {
		if got := replicaPressure(v.used, 85, v.previously); got != v.want {
			t.Errorf("used %.3f, latched %v: got %v", v.used, v.previously, got)
		}
	}
}

func testColdReplica(c Config, hash string) Torrent {
	now := time.Now()
	save := path.Join(c.QBTRoot, "group", "season", "show", hash)
	return Torrent{Hash: hash, Category: c.Category, SavePath: save, ContentPath: path.Join(save, "film.mkv"), State: "stalledUP", Progress: 1, Size: 4, Added: now.Add(-10 * 24 * time.Hour).Unix(), CompletedAt: now.Add(-9 * 24 * time.Hour).Unix(), LastActivity: now.Add(-4 * 24 * time.Hour).Unix(), SwarmSeeds: 2}
}

func TestReplicaProtectsDemandYoungUnknownAndUnsharedSources(t *testing.T) {
	c := testConfig(t)
	original := testColdReplica(c, strings.Repeat("a", 40))
	now := time.Now().Unix()
	if !coldReplica(original, c, now) {
		t.Fatal("cold replica was not selected")
	}
	for name, change := range map[string]func(*Torrent){
		"incomplete": func(t *Torrent) { t.Progress = .9 }, "upload": func(t *Torrent) { t.UpSpeed = 1 }, "leecher": func(t *Torrent) { t.Leechers = 1 },
		"recent completion": func(t *Torrent) { t.CompletedAt = now - 3600 }, "recent demand": func(t *Torrent) { t.LastActivity = now - 3600 },
		"unknown history": func(t *Torrent) { t.LastActivity = 0 }, "only seed": func(t *Torrent) { t.SwarmSeeds = 1 },
		"forced": func(t *Torrent) { t.ForceStart = true }, "checking": func(t *Torrent) { t.State = "checkingUP" }, "active": func(t *Torrent) { t.State = "uploading" },
		"protected": func(t *Torrent) { t.Tags = "foo, Keep" }, "hash mismatch": func(t *Torrent) { t.SavePath = path.Dir(t.SavePath) },
		"stopped": func(t *Torrent) { t.State = "stoppedUP" }, "swarm wants download": func(t *Torrent) { t.SwarmLeechers = 2 }, "unknown swarm demand": func(t *Torrent) { t.SwarmLeechers = -1 }, "foreign category": func(t *Torrent) { t.Category = "manual" },
	} {
		t.Run(name, func(t *testing.T) {
			v := original
			change(&v)
			if coldReplica(v, c, now) {
				t.Fatal("eligible")
			}
		})
	}
	connected := original
	connected.SwarmSeeds = -1
	connected.ConnectedSeeds = 1
	if !coldReplica(connected, c, now) {
		t.Fatal("connected full seed not recognized")
	}
}

func TestReplicaRejectsExtraAndIndirectFiles(t *testing.T) {
	c := testConfig(t)
	v := testColdReplica(c, strings.Repeat("a", 40))
	dir, e := replicaDir(c, v.SavePath, v.Hash)
	must(t, e)
	must(t, os.MkdirAll(dir, 0755))
	file := filepath.Join(dir, "film.mkv")
	must(t, os.WriteFile(file, []byte("data"), 0600))
	files := []File{{Name: "film.mkv", Size: 4, Progress: 1}}
	must(t, inspectReplicaFiles(t.Context(), c, v, files))
	extra := filepath.Join(dir, "unmanaged")
	must(t, os.WriteFile(extra, []byte("data"), 0600))
	if e = inspectReplicaFiles(t.Context(), c, v, files); e == nil {
		t.Fatal("unknown file accepted")
	}
	must(t, os.Remove(extra))
	must(t, os.Link(file, filepath.Join(c.MediaRoot, "shared")))
	if e = inspectReplicaFiles(t.Context(), c, v, files); e == nil {
		t.Fatal("hardlinked file accepted")
	}
	must(t, os.Remove(file))
	must(t, os.Symlink(filepath.Join(c.MediaRoot, "shared"), file))
	if e = inspectReplicaFiles(t.Context(), c, v, files); e == nil {
		t.Fatal("symlink accepted")
	}
}

func TestReplicaConfigurationPinsDedicatedVolume(t *testing.T) {
	c := testConfig(t)
	d, err := os.MkdirTemp("/dev/shm", "anibt-replica-")
	if err != nil {
		t.Skip("second local file system unavailable")
	}
	t.Cleanup(func() { os.Remove(d) })
	c.MediaRoot = d
	out, err := exec.Command("stat", "-f", "-c", "%i", d).Output()
	must(t, err)
	c.ReplicaVolumeID = strings.TrimSpace(string(out))
	c.MaxTorrentGiB = 1
	c.Archive = false
	c.Media = false
	must(t, c.Validate())
	check := func(label string, v Config) {
		t.Helper()
		if v.Validate() == nil {
			t.Fatal("unsafe replica config accepted", label)
		}
	}
	v := c
	v.QBTURL = "http://example.com"
	check("external qB", v)
	v = c
	v.Archive = true
	check("archive", v)
	v = c
	v.Media = true
	check("media", v)
	v = c
	v.ReplicaVolumeID = "0"
	check("mismatched volume", v)
	v = c

	v.MediaRoot = "/etc"
	out, err = exec.Command("stat", "-f", "-c", "%i", "/").Output()
	must(t, err)
	v.ReplicaVolumeID = strings.TrimSpace(string(out))
	check("system volume", v)
}

// Exercise the full controller and its real durable store, including a crash
// after qB accepted the side effect but before the worker received an ACK.
func TestReplicaConfirmsDeletionOnceAcrossRestartThenResumesIntake(t *testing.T) {
	c := testConfig(t)
	c.Archive = false
	c.Media = false
	c.Notify = false
	c.Pool = false
	c.MinFreeGiB = 0
	c.ReplicaVolumeID = "test"
	c.MaxTorrentGiB = 1
	s := testStore(t)
	s.Notify = false
	seed := testColdReplica(c, strings.Repeat("a", 40))
	next := strings.Repeat("c", 40)
	dir, e := replicaDir(c, seed.SavePath, seed.Hash)
	must(t, e)
	must(t, os.MkdirAll(dir, 0755))
	file := filepath.Join(dir, "film.mkv")
	must(t, os.WriteFile(file, []byte("data"), 0600))
	_, e = s.db.Exec("INSERT INTO receipts VALUES('content',?,'completed',?)", seed.Hash, seed.CompletedAt)
	must(t, e)
	must(t, s.Enqueue(t.Context(), "download", "fresh", "ready", "torrent:"+next, Download{Key: "fresh", URL: "magnet:?xt=urn:btih:" + next, Hash: next, SavePath: c.QBTRoot + "/new"}))
	exists := true
	del, add := 0, 0
	used := 86.0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/sync/maindata":
			torrents := map[string]Torrent{}
			if exists {
				torrents[seed.Hash] = seed
			}
			json.NewEncoder(w).Encode(map[string]any{"rid": 1, "full_update": true, "torrents": torrents, "categories": map[string]any{"AniBT": map[string]any{}}, "server_state": map[string]any{"free_space_on_disk": float64(1 << 40)}})
		case "/api/v2/app/preferences":
			json.NewEncoder(w).Encode(map[string]string{"torrent_content_remove_option": "Delete", "save_path": c.QBTRoot})
		case "/api/v2/torrents/files":
			json.NewEncoder(w).Encode([]File{{Name: "film.mkv", Size: 4, Progress: 1}})
		case "/api/v2/torrents/trackers":
			json.NewEncoder(w).Encode([]map[string]any{{"url": "udp://tracker.invalid/announce", "status": 2, "updating": false, "next_announce": time.Now().Unix() + 1800, "num_seeds": 2, "num_leeches": 0}})
		case "/api/v2/torrents/info":
			json.NewEncoder(w).Encode([]Torrent{seed})
		case "/api/v2/torrents/delete":
			must(t, r.ParseForm())
			if r.Form.Get("hashes") != seed.Hash || r.Form.Get("deleteFiles") != "true" {
				t.Error("incorrect target")
			}
			pending, e := s.replicaWindow(context.Background())
			if e != nil || pending.Hash != seed.Hash {
				t.Error("external effect before durable intent")
			}
			exists = false
			del++
			http.Error(w, "lost ACK", http.StatusBadGateway)
		case "/api/v2/torrents/add":
			add++
			fmt.Fprintf(w, `{"success_count":1,"added_torrent_ids":[%q]}`, next)
		default:
			t.Error("unexpected qB call", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	c.QBTURL = server.URL
	controller := func() *Controller {
		ctrl := NewController(c, s, NewQBT(c, false))
		ctrl.measureReplica = func(Config) (float64, error) { return used, nil }
		return ctrl
	}
	worker := controller()
	if worker.Cycle(t.Context()) == nil || del != 1 || add != 0 {
		t.Fatal("lost ACK was treated as success")
	}
	worker = controller()
	if worker.Cycle(t.Context()) == nil || del != 1 || add != 0 {
		t.Fatal("qB absence was mistaken for disk reclamation")
	}
	must(t, os.Remove(file))
	if worker.Cycle(t.Context()) != nil || del != 1 || add != 0 || count(t, s, "SELECT count(*) FROM receipts WHERE outcome='replica reclaimed'") != 0 {
		t.Fatal("unlinked file counted as released volume blocks")
	}
	used = 83
	must(t, worker.Cycle(t.Context()))
	if count(t, s, "SELECT count(*) FROM receipts WHERE key=? AND outcome='replica reclaimed'", seed.Hash) != 1 {
		t.Fatal("no final content receipt")
	}
	must(t, worker.Cycle(t.Context()))
	if del != 1 || add != 0 || worker.Summary()["intake_paused"] != true {
		t.Fatal("pressure latch lost", worker.Summary())
	}
	used = 80
	must(t, worker.Cycle(t.Context()))
	if del != 1 || add != 1 || worker.Summary()["intake_paused"] != false {
		t.Fatal("intake did not resume", worker.Summary())
	}
}

func TestReplicaOverlappingWritesDoNotHoldConfirmedRemovalIndefinitely(t *testing.T) {
	c := testConfig(t)
	c.ReplicaVolumeID = "test"
	c.MaxTorrentGiB = 1
	s := testStore(t)
	s.Notify = false
	hash := strings.Repeat("b", 40)
	now := time.Now().Unix()
	w := replicaWindow{Volume: "test", Hash: hash, SavePath: path.Join(c.QBTRoot, hash), PeakUsed: 87, SentAt: now - 300, UnlinkedAt: now - 121}
	must(t, saveReplicaWindow(t.Context(), s.db, w))
	ctrl := NewController(c, s, NewQBT(c, false))
	ctrl.measureReplica = func(Config) (float64, error) { return 88, nil }
	paused, e := ctrl.reclaimReplica(t.Context(), Snapshot{At: now, Torrents: map[string]Torrent{}})
	must(t, e)
	if !paused || ctrl.q.Requests != 0 || count(t, s, "SELECT count(*) FROM events WHERE kind='reclaim' AND details LIKE '%净增量仍未观测到%'") != 1 {
		t.Fatal("missing bounded reconciliation")
	}
	w, e = s.replicaWindow(t.Context())
	must(t, e)
	if w.Hash != "" || w.Volume == "" {
		t.Fatal("pressure latch or pending identity incorrect", w)
	}
}

func TestReplicaRevalidatesTheEntireInventoryBeforeRemoval(t *testing.T) {
	c := testConfig(t)
	c.Archive = false
	c.Media = false
	c.Notify = false
	c.Pool = false
	c.ReplicaVolumeID = "test"
	c.MaxTorrentGiB = 1
	s := testStore(t)
	s.Notify = false
	seed := testColdReplica(c, strings.Repeat("a", 40))
	dir, e := replicaDir(c, seed.SavePath, seed.Hash)
	must(t, e)
	must(t, os.MkdirAll(dir, 0755))
	must(t, os.WriteFile(filepath.Join(dir, "film.mkv"), []byte("data"), 0600))
	_, e = s.db.Exec("INSERT INTO receipts VALUES('content',?,'completed',?)", seed.Hash, seed.CompletedAt)
	must(t, e)
	for _, scenario := range []string{"keep", "demand", "overlap", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/app/preferences":
					json.NewEncoder(w).Encode(map[string]string{"torrent_content_remove_option": "Delete", "save_path": c.QBTRoot})
				case "/api/v2/torrents/files":
					json.NewEncoder(w).Encode([]File{{Name: "film.mkv", Size: 4, Progress: 1}})
				case "/api/v2/torrents/info":
					var item map[string]any
					must(t, json.Unmarshal(encode(seed), &item))
					items := []map[string]any{item}
					switch scenario {
					case "keep":
						item["tags"] = "keep"
					case "demand":
						item["num_leechs"] = 1
					case "overlap":
						items = append(items, map[string]any{"hash": strings.Repeat("b", 40), "category": "manual", "save_path": seed.SavePath, "content_path": seed.ContentPath})
					case "missing":
						delete(item, "force_start")
					}
					json.NewEncoder(w).Encode(items)
				default:
					t.Error("unexpected qB call", r.URL.Path)
				}
			}))
			defer server.Close()
			c.QBTURL = server.URL
			ctrl := NewController(c, s, NewQBT(c, false))
			ctrl.measureReplica = func(Config) (float64, error) { return 86, nil }
			_, err := ctrl.reclaimReplica(t.Context(), Snapshot{At: time.Now().Unix(), Torrents: map[string]Torrent{seed.Hash: seed}})
			if (err != nil) != (scenario == "missing") {
				t.Fatalf("unexpected result %v", err)
			}
			pending, e := s.replicaWindow(t.Context())
			must(t, e)
			if pending.Hash != "" {
				t.Fatal("persisted unsafe removal", pending)
			}
		})
	}
}

func TestReplicaRealTrackerFreshnessAndDemandAcrossTrackers(t *testing.T) {
	now := time.Now().Unix()
	fresh := func(leeches int, seeds int) map[string]any {
		return map[string]any{"url": "udp://tracker.example/announce", "status": 2, "updating": false, "next_announce": now + 600, "num_leeches": leeches, "num_seeds": seeds}
	}
	for _, tc := range []struct {
		name      string
		change    func(map[string]any)
		other     map[string]any
		connected int
		want      bool
	}{
		{"healthy", nil, nil, 0, true},
		{"real connected peer", nil, nil, 1, true},
		{"only DHT", func(row map[string]any) { row["url"] = "** [DHT] **" }, nil, 0, false},
		{"only our seed", func(row map[string]any) { row["num_seeds"] = 1 }, nil, 0, false},
		{"second tracker has demand", nil, fresh(1, 10), 1, false},
		{"updating", func(row map[string]any) { row["updating"] = true }, nil, 0, false},
		{"old announcement", func(row map[string]any) { row["next_announce"] = now - 1 }, nil, 0, false},
		{"missing demand", func(row map[string]any) { delete(row, "num_leeches") }, nil, 1, false},
		{"tracker offline", func(row map[string]any) { row["status"] = 4 }, nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := fresh(0, 2)
			if tc.change != nil {
				tc.change(row)
			}
			rows := []map[string]any{row}
			if tc.other != nil {
				rows = append(rows, tc.other)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(rows) }))
			defer srv.Close()
			c := testConfig(t)
			c.QBTURL = srv.URL
			ok, e := NewQBT(c, true).replicaSwarmIsIdle(t.Context(), Torrent{Hash: strings.Repeat("b", 40), ConnectedSeeds: tc.connected})
			must(t, e)
			if ok != tc.want {
				t.Fatalf("eligible=%v", ok)
			}
		})
	}
}

func TestReplicaAdmissionReservesBytesAcrossSixStalledAndAmbiguousAdds(t *testing.T) {
	c := testConfig(t)
	c.Pool = false
	c.Archive = false
	c.Media = false
	c.Notify = false
	c.MinFreeGiB = 0
	c.MaxTorrentGiB = 1
	c.ReplicaVolumeID = "test"
	c.AddBatch = 3
	s := testStore(t)
	s.Notify = false
	entries := map[string]Torrent{}
	for i := 0; i < 6; i++ {
		h := fmt.Sprintf("%040x", i+1)
		entries[h] = Torrent{Hash: h, State: "stalledDL", AmountLeft: 15, Size: 30, Progress: 0.5, Category: c.Category, SavePath: path.Join(c.QBTRoot, h)}
	}
	// 120 available - 6*15 outstanding - 10 awaiting an add receipt = 20.
	// Even with six existing jobs a 12-byte torrent fits; a second does not.
	unseen := fmt.Sprintf("%040x", 99)
	d := Download{Key: "submitted", Hash: unseen, SizeBytes: 10, Submitted: time.Now().Unix()}
	must(t, s.Enqueue(t.Context(), "download", d.Key, "submitted", "torrent:"+unseen, d))
	for i := 0; i < 2; i++ {
		h := fmt.Sprintf("%040x", 100+i)
		key := fmt.Sprint(i)
		must(t, s.Enqueue(t.Context(), "download", key, "ready", "torrent:"+h, Download{Key: key, Hash: h, URL: "magnet:?xt=urn:btih:" + h, SizeBytes: 12}))
	}
	adds := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/sync/maindata":
			json.NewEncoder(w).Encode(map[string]any{"rid": 1, "full_update": true, "torrents": entries, "categories": map[string]any{"AniBT": map[string]any{}}, "server_state": map[string]any{"free_space_on_disk": 120}})
		case "/api/v2/torrents/add":
			adds++
			fmt.Fprint(w, `{"pending_count":1}`)
		default:
			t.Error("unexpected qB call", r.URL.Path)
		}
	}))
	defer srv.Close()
	c.QBTURL = srv.URL
	ctrl := NewController(c, s, NewQBT(c, false))
	ctrl.measureReplica = func(Config) (float64, error) { return 10, nil }
	// This artificial free-space probe is smaller than the real FS by design.
	// Use 100% for the ordinary pressure monitor; replica pressure is injected.
	c.MaxDiskPercent = 100
	ctrl.c.MaxDiskPercent = 100
	must(t, ctrl.Cycle(t.Context()))
	if adds != 1 || count(t, s, "SELECT count(*) FROM tasks WHERE phase='ready'") != 1 {
		t.Fatal("healthy candidate or reservation lost", adds)
	}
	// Once an add appears in qB, its remaining bytes replace its reservation.
	entries[unseen] = Torrent{Hash: unseen, State: "downloading", AmountLeft: 7, Size: 10, Progress: .3}
	ts, err := s.Downloads(t.Context())
	must(t, err)
	budget, err := replicaAdmissionBudget(c, Snapshot{Torrents: entries, Server: map[string]float64{"free_space_on_disk": 120}}, ts)
	must(t, err)
	if budget != 11 {
		t.Fatalf("double-counted an observed hash: remaining=%v", budget)
	}
}
