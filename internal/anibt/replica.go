package anibt

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

// A row exists throughout the pressure window. A pending hash is committed
// before qB is asked to remove it and survives a lost response or a restart.
type replicaWindow struct {
	Volume     string
	Hash       string
	SavePath   string
	Added      int64
	SentAt     int64
	Attempts   int
	PeakUsed   float64
	UnlinkedAt int64
}

func replicaPressure(used, high float64, latched bool) bool {
	if latched {
		return used > high-5
	}
	return used >= high
}

func (s *Store) replicaWindow(ctx context.Context) (w replicaWindow, err error) {
	var raw string
	err = s.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='replica_reclaim'").Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return w, nil
	}
	if err != nil {
		return w, err
	}
	if err = json.Unmarshal([]byte(raw), &w); err != nil || w.Volume == "" {
		return w, fmt.Errorf("invalid stored replica pressure window")
	}
	return w, nil
}

func saveReplicaWindow(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, w replicaWindow) error {
	_, err := exec.ExecContext(ctx, "INSERT INTO meta VALUES('replica_reclaim',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", string(encode(w)))
	return err
}

func coldReplica(t Torrent, c Config, now int64) bool {
	return t.Managed(c) && hashPattern.MatchString(t.Hash) && path.Base(t.SavePath) == t.Hash &&
		within(t.SavePath, t.ContentPath) &&
		!splitSet(strings.ToLower(t.Tags))["keep"] && !t.ForceStart && t.State == "stalledUP" &&
		t.Progress == 1 && t.Size > 0 && t.Added > 0 && t.CompletedAt >= t.Added && t.CompletedAt <= now-7*86400 &&
		t.LastActivity > 0 && t.LastActivity <= now-2*86400 && t.SwarmLeechers == 0 && t.Leechers == 0 && t.UpSpeed == 0 && t.DownSpeed == 0 &&
		(t.SwarmSeeds >= 2 || t.ConnectedSeeds > 0)
}

// A dedicated hash directory is the deletion boundary. Check all categories,
// including other tasks that currently have a save path but no content path.
func replicaPathsExclusive(target Torrent, inventory map[string]Torrent) bool {
	for h, t := range inventory {
		if h == target.Hash {
			continue
		}
		if !within("/", t.SavePath) || within(target.SavePath, t.SavePath) {
			return false
		}
		owned := t.ContentPath
		if owned == "" {
			owned = t.SavePath
		}
		if !within("/", owned) || within(owned, target.SavePath) || within(target.SavePath, owned) {
			return false
		}
	}
	return true
}

func (c *Controller) reclaimReplica(ctx context.Context, snap Snapshot) (bool, error) {
	used, err := c.measureReplica(c.c)
	if err != nil {
		return true, err
	}
	w, err := c.s.replicaWindow(ctx)
	if err != nil {
		return true, err
	}
	if w.Volume != "" && w.Volume != c.c.ReplicaVolumeID {
		return true, fmt.Errorf("pending replica work belongs to another volume")
	}
	c.replicaPending = w.Hash
	target, present := snap.Torrents[w.Hash]
	// Concurrent, already-admitted writes can raise usage while qB unlinks
	// files. Remember the highest observation so delayed space release counts.
	if w.Hash != "" && used > w.PeakUsed {
		w.PeakUsed = used
		if err = saveReplicaWindow(ctx, c.s.db, w); err != nil {
			return true, err
		}
	}
	if w.Hash != "" && !present {
		gone, err := replicaFilesGone(ctx, c.c, w)
		if err != nil {
			return true, err
		}
		if !gone {
			return true, fmt.Errorf("qB removed replica %s; waiting for local files", w.Hash)
		}
		message := "AniBT 已回收冷副本：" + w.Hash
		if used >= w.PeakUsed {
			if w.UnlinkedAt == 0 {
				w.UnlinkedAt = snap.At
				return true, saveReplicaWindow(ctx, c.s.db, w)
			}
			if snap.At-w.UnlinkedAt < 120 {
				return true, nil
			}
			// Concurrent writes can fully mask freed blocks. Both the qB item
			// and its files are gone; allow one more decision after two minutes.
			message += "；等待两分钟后，卷可用空间净增量仍未观测到"
		}
		err = c.s.tx(ctx, func(tx *sql.Tx) error {
			if err := receipt(ctx, tx, "content", w.Hash, "replica reclaimed", snap.At); err != nil {
				return err
			}
			if err := c.s.event(ctx, tx, "reclaim:"+w.Hash, "reclaim", message, snap.At); err != nil {
				return err
			}
			return saveReplicaWindow(ctx, tx, replicaWindow{Volume: w.Volume})
		})
		c.replicaPending = ""
		return true, err
	}
	if w.Hash != "" && (target.SavePath != w.SavePath || target.Added != w.Added) {
		return true, fmt.Errorf("pending replica identity changed")
	}
	active := replicaPressure(used, c.c.MaxDiskPercent, w.Volume != "")
	if !active {
		if w.Hash != "" && snap.At-w.SentAt < 120 {
			return true, nil
		}
		// If the original qB generation still exists beyond its observation
		// window, stop retrying when space has already recovered.
		c.replicaPending = ""
		if w.Volume != "" {
			_, err = c.s.db.ExecContext(ctx, "DELETE FROM meta WHERE key='replica_reclaim'")
		}
		return false, err
	}
	if w.Volume == "" {
		w.Volume = c.c.ReplicaVolumeID
		if err = saveReplicaWindow(ctx, c.s.db, w); err != nil {
			return true, err
		}
	}
	if w.Hash != "" {
		if snap.At-w.SentAt < 120 {
			return true, nil
		}
		if w.Attempts >= c.c.MaxAttempts || !coldReplica(target, c.c, snap.At) {
			return true, fmt.Errorf("unconfirmed replica request for %s", w.Hash)
		}
	} else {
		var ok bool
		target, ok = c.nextColdReplica(snap)
		if !ok {
			return true, nil
		}

	}
	return true, c.submitReplicaRemoval(ctx, snap, target, w)
}

func (c *Controller) nextColdReplica(snap Snapshot) (Torrent, bool) {
	candidates := make([]Torrent, 0)
	for _, t := range snap.Torrents {
		if coldReplica(t, c.c, snap.At) {
			candidates = append(candidates, t)
		}
	}
	slices.SortFunc(candidates, func(a, b Torrent) int {
		if a.LastActivity < b.LastActivity {
			return -1
		}
		if a.LastActivity > b.LastActivity {
			return 1
		}
		return strings.Compare(a.Hash, b.Hash)
	})
	if len(candidates) == 0 {
		return Torrent{}, false
	}
	i := slices.IndexFunc(candidates, func(t Torrent) bool { return t.Hash == c.replicaAfter })
	target := candidates[(i+1)%len(candidates)]
	c.replicaAfter = target.Hash
	return target, true
}

func (c *Controller) submitReplicaRemoval(ctx context.Context, snap Snapshot, target Torrent, w replicaWindow) error {
	if !replicaPathsExclusive(target, snap.Torrents) {
		return nil
	}
	var completed bool
	err := c.s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM receipts WHERE kind='content' AND key=? AND outcome='completed') AND NOT EXISTS(SELECT 1 FROM tasks WHERE resource=?)`, target.Hash, "torrent:"+target.Hash).Scan(&completed)
	if err != nil || !completed {
		return err
	}
	if err = c.q.verifyReplicaRemoval(ctx); err != nil {
		return err
	}
	files, err := c.q.Files(ctx, target.Hash)
	if err != nil {
		return err
	}
	if err = inspectReplicaFiles(ctx, c.c, target, files); err != nil {
		return err
	}
	// The proof must still hold after the directory walk and manifest request.
	// An unfiltered, fresh inventory also includes torrents outside our category.
	fresh, err := c.q.replicaInventory(ctx, target.Hash)
	if err != nil {
		return err
	}
	current, ok := fresh[target.Hash]
	if !ok || current.Added != target.Added || current.SavePath != target.SavePath || current.ContentPath != target.ContentPath || current.Size != target.Size || !coldReplica(current, c.c, time.Now().Unix()) || !replicaPathsExclusive(current, fresh) {
		return nil
	}
	ok, err = c.q.replicaSwarmIsIdle(ctx, current)
	if err != nil || !ok {
		return err
	}
	used, err := c.measureReplica(c.c)
	if err != nil || !replicaPressure(used, c.c.MaxDiskPercent, true) {
		return err
	}
	w.Hash, w.Added, w.SavePath = target.Hash, target.Added, target.SavePath
	w.PeakUsed = used
	w.Attempts++
	w.SentAt = time.Now().Unix()
	if err = saveReplicaWindow(ctx, c.s.db, w); err != nil {
		return err
	}
	c.replicaPending = w.Hash
	_, err = c.q.form(ctx, "torrents/delete", url.Values{"hashes": {w.Hash}, "deleteFiles": {"true"}})
	return err
}
