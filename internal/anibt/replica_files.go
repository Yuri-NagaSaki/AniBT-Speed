package anibt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

func replicaUsedPercent(c Config) (float64, error) {
	var volume, system syscall.Statfs_t
	if err := syscall.Statfs(c.MediaRoot, &volume); err != nil {
		return 0, err
	}
	if err := syscall.Statfs("/", &system); err != nil {
		return 0, err
	}
	words := volume.Fsid.X__val
	id := fmt.Sprintf("%x", uint64(uint32(words[0]))<<32|uint64(uint32(words[1])))
	if volume.Blocks == 0 || volume.Fsid == system.Fsid || id != c.ReplicaVolumeID || id == "0" {
		return 0, fmt.Errorf("replica media volume identity mismatch")
	}
	return 100 * (1 - float64(volume.Bavail)/float64(volume.Blocks)), nil
}

func replicaDir(c Config, save, hash string) (string, error) {
	if !hashPattern.MatchString(hash) || !within(c.QBTRoot, save) || path.Base(save) != hash || save == c.QBTRoot {
		return "", fmt.Errorf("unsafe replica save path")
	}
	rel, err := filepath.Rel(c.QBTRoot, save)
	if err != nil {
		return "", err
	}
	return filepath.Join(c.MediaRoot, rel), nil
}

// Match every directory entry before delegating deletion to qB. Requiring
// ordinary, single-link files on this volume also excludes shared inodes.
func inspectReplicaFiles(ctx context.Context, c Config, t Torrent, files []File) error {
	dir, err := replicaDir(c, t.SavePath, t.Hash)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || resolved != dir {
		return fmt.Errorf("replica directory missing or indirect")
	}
	root, err := os.Stat(c.MediaRoot)
	if err != nil {
		return err
	}
	dev := root.Sys().(*syscall.Stat_t).Dev
	names := map[string]int64{}
	dirs := map[string]bool{".": true}
	var total int64
	for _, f := range files {
		if !fs.ValidPath(f.Name) || f.Name == "." || strings.Contains(f.Name, "\\") || !within(t.ContentPath, path.Join(t.SavePath, f.Name)) || f.Progress != 1 || f.Size < 0 {
			return fmt.Errorf("unsafe or incomplete replica manifest")
		}
		if _, dup := names[f.Name]; dup {
			return fmt.Errorf("duplicate replica manifest entry")
		}
		names[f.Name] = f.Size
		total += f.Size
		for parent := path.Dir(f.Name); !dirs[parent]; parent = path.Dir(parent) {
			dirs[parent] = true
		}
	}
	if total != t.Size || total == 0 {
		return fmt.Errorf("replica manifest size mismatch")
	}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, e := filepath.Rel(dir, p)
		if e != nil {
			return e
		}
		st, e := d.Info()
		if e != nil {
			return e
		}
		inode := st.Sys().(*syscall.Stat_t)
		if inode.Dev != dev {
			return fmt.Errorf("replica directory crosses filesystems")
		}
		if st.IsDir() && dirs[rel] {
			return nil
		}
		size, ok := names[rel]
		if !ok || !st.Mode().IsRegular() || inode.Nlink != 1 || st.Size() != size {
			return fmt.Errorf("replica directory differs from qB manifest")
		}
		delete(names, rel)
		return nil
	})
	if err != nil {
		return err
	}
	if len(names) > 0 {
		return fmt.Errorf("replica files missing")
	}
	return nil
}

func replicaFilesGone(ctx context.Context, c Config, w replicaWindow) (bool, error) {
	dir, err := replicaDir(c, w.SavePath, w.Hash)
	if err != nil {
		return false, err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil || resolved != filepath.Dir(dir) {
		return false, fmt.Errorf("replica parent missing or indirect")
	}
	_, err = os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	empty := true
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if !d.IsDir() {
			empty = false
			return fs.SkipAll
		}
		return ctx.Err()
	})
	return empty, err
}

// Reserve unfinished bytes, not torrent slots. The configured low-free floor
// remains available to the host. The volume's high/low policy governs intake
// as actual use grows. Sparse or preallocated data is budgeted conservatively.
func replicaAdmissionBudget(c Config, snap Snapshot, downloads []Task) (float64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(c.MediaRoot, &st); err != nil {
		return 0, err
	}
	free := float64(st.Bavail) * float64(st.Bsize)
	if remote, ok := snap.Server["free_space_on_disk"]; ok {
		free = min(free, remote)
	}
	budget := free - c.MinFreeGiB*(1<<30)
	upper := c.MaxTorrentGiB * (1 << 30)
	for _, t := range snap.Torrents {
		if t.Progress >= 1 {
			continue
		}
		remaining := upper
		if t.Size > 0 {
			remaining = float64(t.Size)
		}
		if t.AmountLeft > 0 {
			remaining = float64(t.AmountLeft)
		}
		budget -= remaining
	}
	seen := map[string]bool{}
	for _, task := range downloads {
		if task.Phase != "submitted" {
			continue
		}
		var d Download
		if err := json.Unmarshal(task.Data, &d); err != nil {
			return 0, err
		}
		if _, present := snap.Torrents[d.Hash]; present || seen[d.Hash] {
			continue
		}
		seen[d.Hash] = true
		size := upper
		if d.SizeBytes > 0 {
			size = float64(d.SizeBytes)
		}
		budget -= size
	}
	return budget, nil
}
