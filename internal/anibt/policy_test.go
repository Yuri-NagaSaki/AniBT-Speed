package anibt

import (
	"fmt"
	"math/rand/v2"
	"path"
	"strings"
	"testing"
	"time"
)

func TestPathOwnershipPermutation(t *testing.T) {
	paths := []string{"/media/AniBT/Show", "/media/AniBT/Show-Extras", "/media/AniBT/Show/episode.mkv", "/media/AniBT/Show 2", "/media/AniBT/Show/child/x", "/media/AniBT/Show"}
	for i := 0; i < 100; i++ {
		rand.Shuffle(len(paths), func(i, j int) { paths[i], paths[j] = paths[j], paths[i] })
		ts := map[string]Torrent{}
		for j, p := range paths {
			h := fmt.Sprint(j)
			ts[h] = Torrent{Hash: h, ContentPath: p}
		}
		got := SharedContent(ts)
		for a, x := range ts {
			want := false
			for b, y := range ts {
				if a != b && (x.ContentPath == y.ContentPath || strings.HasPrefix(x.ContentPath, y.ContentPath+"/") || strings.HasPrefix(y.ContentPath, x.ContentPath+"/")) {
					want = true
				}
			}
			if got[a] != want {
				t.Fatalf("ownership mismatch %v %s", paths, a)
			}
		}
	}
}
func TestArchivePolicyPreservesActiveAndProtectedTorrents(t *testing.T) {
	c := testConfig(t)
	now := time.Now().Unix()
	ts := map[string]Torrent{}
	for i := 0; i < 10; i++ {
		h := fmt.Sprintf("%040x", i)
		ts[h] = Torrent{Hash: h, Name: "Show", Category: c.Category, SavePath: c.QBTRoot + "/" + h, ContentPath: c.QBTRoot + "/" + h + "/file.mkv", Progress: 1, State: "stoppedUP", CompletedAt: now - 100*86400}
	}
	excluded := map[int]func(*Torrent){0: func(t *Torrent) { t.Tags = "keep" }, 1: func(t *Torrent) { t.State = "forcedUP" }, 2: func(t *Torrent) { t.UpSpeed = 1 }, 3: func(t *Torrent) { t.Leechers = 1 }, 4: func(t *Torrent) { t.Progress = 0.9; t.State = "downloading" }, 5: func(t *Torrent) { t.CompletedAt = 0 }, 6: func(t *Torrent) { t.CompletedAt = now - 89*86400 }}
	for i, change := range excluded {
		h := fmt.Sprintf("%040x", i)
		x := ts[h]
		change(&x)
		ts[h] = x
	}
	plan := PlanArchive(ts, c, now)
	if len(plan) != 3 {
		t.Fatal(plan)
	}
	for _, x := range plan {
		for i := range excluded {
			if x.Hash == fmt.Sprintf("%040x", i) {
				t.Fatal("protected torrent archived", x)
			}
		}
	}
	// A foreign shared root cannot be harmed: archives never delete data.
	ts["foreign"] = Torrent{ContentPath: c.QBTRoot}
	if len(PlanArchive(ts, c, now)) != 3 {
		t.Fatal("unrelated shared path blocked safe archive")
	}
	c.ArchiveAfterDays = 0
	if len(PlanArchive(ts, c, now)) != 0 {
		t.Fatal("zero days must disable age archival")
	}
}
func TestQueuePreservesDemandAndExposure(t *testing.T) {
	c := testConfig(t)
	c.PoolTarget = 1
	now := time.Now().Unix()
	base := Torrent{Category: c.Category, SavePath: c.QBTRoot, State: "uploading", Progress: 1, CompletedAt: now - 86400, Added: 1}
	a, b := base, base
	a.Hash = "a"
	a.UpSpeed = 100
	b.Hash = "b"
	b.State = "stoppedUP"
	ts := map[string]Torrent{"a": a, "b": b}
	if plan := PlanQueue(ts, c, map[string]Exposure{"a": {Started: now - 10000}}, now, true); len(plan) != 0 {
		t.Fatal("active demand stopped", plan)
	}
	a.UpSpeed = 0
	ts["a"] = a
	if plan := PlanQueue(ts, c, map[string]Exposure{"a": {Started: now - 1}}, now, true); len(plan) != 0 {
		t.Fatal("minimum exposure ignored", plan)
	}
	if plan := PlanQueue(ts, c, map[string]Exposure{"a": {Started: now - 10000}}, now, true); len(plan) != 2 {
		t.Fatal("idle rotation missing", plan)
	}
}
func TestQueueFullPoolModeResumesWithoutStopping(t *testing.T) {
	c := testConfig(t)
	c.PoolTarget = 0
	c.PoolBatch = 2
	if err := c.Validate(); err != nil {
		t.Fatalf("PoolTarget=0 must validate: %v", err)
	}
	now := time.Now().Unix()
	base := Torrent{Category: c.Category, SavePath: c.QBTRoot, Progress: 1, CompletedAt: now - 86400, Added: 1}
	active, scarce, cold, hotT := base, base, base, base
	active.Hash, active.State = "active", "stalledUP"
	scarce.Hash, scarce.State, scarce.SwarmLeechers, scarce.SwarmSeeds = "scarce", "stoppedUP", 40, 2
	cold.Hash, cold.State = "cold", "stoppedUP"
	hotT.Hash, hotT.State, hotT.CompletedAt = "hot", "stoppedUP", now-60
	ts := map[string]Torrent{"active": active, "scarce": scarce, "cold": cold, "hot": hotT}
	plan := PlanQueue(ts, c, map[string]Exposure{"active": {Started: now - 99999}}, now, true)
	if len(plan) != 1 || plan[0].Kind != "start" {
		t.Fatalf("full-pool mode must only start, got %+v", plan)
	}
	if len(plan[0].Hashes) != 2 || plan[0].Hashes[0] != "hot" || plan[0].Hashes[1] != "scarce" {
		t.Fatalf("expected hot then scarce resumed, got %+v", plan[0].Hashes)
	}
}
func TestQueueScarcityPriority(t *testing.T) {
	c := testConfig(t)
	c.PoolTarget = 2
	c.PoolBatch = 10
	now := time.Now().Unix()
	base := Torrent{Category: c.Category, SavePath: c.QBTRoot, Progress: 1, CompletedAt: now - 86400, Added: 1}

	// 1. Resuming from stopped prefers highest scarcity (leechers / (seeds+1)).
	scarce, saturated, cold := base, base, base
	scarce.Hash, scarce.State, scarce.SwarmLeechers, scarce.SwarmSeeds = "scarce", "stoppedUP", 50, 2
	saturated.Hash, saturated.State, saturated.SwarmLeechers, saturated.SwarmSeeds = "saturated", "stoppedUP", 50, 100
	cold.Hash, cold.State = "cold", "stoppedUP"
	plan := PlanQueue(map[string]Torrent{"scarce": scarce, "saturated": saturated, "cold": cold}, c, map[string]Exposure{}, now, false)
	if len(plan) != 1 || plan[0].Kind != "start" || len(plan[0].Hashes) != 2 || plan[0].Hashes[0] != "scarce" || plan[0].Hashes[1] != "saturated" {
		t.Fatalf("expected scarce then saturated resumed, got %+v", plan)
	}

	// 2. Evicting excess idle torrents pauses cold/oversaturated before scarce.
	aScarce, aSaturated, aCold := base, base, base
	aScarce.Hash, aScarce.State, aScarce.SwarmLeechers, aScarce.SwarmSeeds = "a-scarce", "stalledUP", 40, 2
	aSaturated.Hash, aSaturated.State, aSaturated.SwarmLeechers, aSaturated.SwarmSeeds = "a-sat", "stalledUP", 40, 100
	aCold.Hash, aCold.State, aCold.LastActivity = "a-cold", "stalledUP", now-7200
	plan = PlanQueue(map[string]Torrent{"a-scarce": aScarce, "a-sat": aSaturated, "a-cold": aCold}, c, map[string]Exposure{}, now, false)
	if len(plan) != 1 || plan[0].Kind != "stop" || len(plan[0].Hashes) != 1 || plan[0].Hashes[0] != "a-cold" {
		t.Fatalf("expected coldest torrent paused first, got %+v", plan)
	}

	// 3. Rotation must not evict an active scarce torrent for an already-exposed cold torrent.
	c.PoolTarget = 1
	ex := map[string]Exposure{
		"a-scarce": {Started: now - 10000},
		"cold":     {Last: now - 5000},
	}
	plan = PlanQueue(map[string]Torrent{"a-scarce": aScarce, "cold": cold}, c, ex, now, true)
	if len(plan) != 0 {
		t.Fatalf("scarce active torrent must not be rotated out for exposed cold torrent, got %+v", plan)
	}
}
func FuzzSharedContent(f *testing.F) {
	f.Add("Show-Extra", "Show/a", "Show")
	f.Fuzz(func(t *testing.T, a, b, c string) {
		paths := []string{a, b, c}
		ts := map[string]Torrent{}
		for i, p := range paths {
			if strings.ContainsAny(p, "\x00") || strings.Contains(p, "..") || strings.Contains(p, "//") || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || p == "" || p == "." || path.Clean("/media/"+p) != "/media/"+p {
				return
			}
			ts[fmt.Sprint(i)] = Torrent{ContentPath: "/media/" + p}
		}
		got := SharedContent(ts)
		for i, x := range ts {
			want := false
			for j, y := range ts {
				if i != j && (within(x.ContentPath, y.ContentPath) || within(y.ContentPath, x.ContentPath)) {
					want = true
				}
			}
			if got[i] != want {
				t.Fatalf("%v %+v", ts, got)
			}
		}
	})
}
