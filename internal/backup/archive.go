package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/MasonKimball05/homebase/internal/quiet"
)

const stampFormat = "20060102-150405"

var fileRe = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,39})-(\d{8}-\d{6})\.zip$`)

func fileName(app string, at time.Time) string { return app + "-" + at.Format(stampFormat) + ".zip" }

// madeAt reads the time from one of our own file names for this app. Anything
// else in the folder isn't ours, and is never touched.
func madeAt(app, name string) (time.Time, bool) {
	m := fileRe.FindStringSubmatch(name)
	if m == nil || m[1] != app {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation(stampFormat, m[2], time.Local)
	return t, err == nil
}

// archive writes the paths into one zip at dst. It appears there only once
// it's complete and has been read back.
func archive(ctx context.Context, paths []string, dst string) error {
	tmp := dst + ".partial"
	defer os.Remove(tmp) // gone already if all went well
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)

	var where strings.Builder
	where.WriteString("To restore: stop the app on the dashboard, put each of these back where it came from, and start it.\n\n")
	used := map[string]bool{"restore.txt": true}
	for _, p := range paths {
		name := filepath.Base(p)
		for i := 2; used[strings.ToLower(name)]; i++ {
			name = fmt.Sprintf("%s (%d)", filepath.Base(p), i)
		}
		used[strings.ToLower(name)] = true
		fmt.Fprintf(&where, "%s  ->  %s\n", name, p)
		if err := addPath(ctx, zw, p, name); err != nil {
			return err
		}
	}
	w, err := zw.Create("RESTORE.txt")
	if err == nil {
		_, err = io.WriteString(w, where.String())
	}
	if err := errors.Join(err, zw.Close(), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := verify(tmp); err != nil {
		return fmt.Errorf("the finished backup doesn't read back: %w", err)
	}
	return os.Rename(tmp, dst)
}

// addPath adds a file, or a folder and everything in it, as name/...
func addPath(ctx context.Context, zw *zip.Writer, root, name string) error {
	root, err := filepath.EvalSymlinks(root) // the path you named may be a link; ones inside aren't followed
	if err != nil {
		return err // a path in the config that isn't there is a mistake worth hearing about
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
		if p != root && !d.Type().IsRegular() {
			return nil // folders come with their files; links and sockets aren't data
		}
		if d.IsDir() || BesideDatabase(p) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		entry := filepath.ToSlash(filepath.Join(name, rel))
		db, err := IsSQLite(p)
		if errors.Is(err, fs.ErrNotExist) && p != root {
			return nil // a temporary file that went away as we got to it
		}
		if err != nil {
			return err
		}
		if !db {
			return addFile(zw, p, entry)
		}
		snap, err := Snapshot(ctx, p)
		if err != nil {
			return err
		}
		defer os.Remove(snap)
		return addFile(zw, snap, entry)
	})
}

func addFile(zw *zip.Writer, p, entry string) error {
	in, err := os.Open(p)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	h := &zip.FileHeader{Name: entry, Method: zip.Deflate, Modified: st.ModTime()}
	h.SetMode(st.Mode())
	w, err := zw.CreateHeader(h)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, in)
	return err
}

var sqliteMagic = []byte("SQLite format 3\x00")

// IsSQLite reports whether a file is an SQLite database.
func IsSQLite(p string) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, len(sqliteMagic))
	if _, err := io.ReadFull(f, head); err != nil {
		return false, nil // shorter than that: not a database
	}
	return bytes.Equal(head, sqliteMagic), nil
}

// BesideDatabase: x.db-wal and friends belong to x.db, whose snapshot already
// has what's in them. Restoring an old one next to it would corrupt it.
func BesideDatabase(p string) bool {
	for _, end := range []string{"-wal", "-shm", "-journal"} {
		if db, ok := strings.CutSuffix(p, end); ok {
			is, _ := IsSQLite(db)
			return is
		}
	}
	return false
}

// A database that's in use can't just be copied: a write halfway through
// leaves a file that doesn't open. SQLite has its own way to copy a live one,
// which Go's standard library can't reach but Python's can. The result is
// checked, and folded into a single file (no -wal next to it).
const snapshotPy = `
import pathlib, sqlite3, sys
src = sqlite3.connect(pathlib.Path(sys.argv[1]).absolute().as_uri() + "?mode=rw", uri=True, timeout=60)
dst = sqlite3.connect(sys.argv[2])
src.backup(dst)
src.close()
dst.execute("PRAGMA journal_mode=DELETE")
said = dst.execute("PRAGMA integrity_check").fetchone()[0]
dst.close()
if said != "ok": sys.exit("the copy is damaged: " + said)
`

// Snapshot copies a database that may be in use to a temporary file (the
// caller removes it).
func Snapshot(ctx context.Context, db string) (string, error) {
	tmp, err := os.CreateTemp("", "homebase-backup-*.db")
	if err != nil {
		return "", err
	}
	tmp.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, Python(), "-c", snapshotPy, db, tmp.Name())
	quiet.Hide(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(tmp.Name())
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		return "", fmt.Errorf("copying the database %s: %v: %s", db, err, lines[len(lines)-1])
	}
	return tmp.Name(), nil
}

// Python is what it's called on this system.
func Python() string {
	if runtime.GOOS == "windows" {
		return "python"
	}
	return "python3"
}

// verify reads every file in the zip, which checks each against its checksum.
func verify(p string) error {
	zr, err := zip.OpenReader(p)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, r)
		if err = errors.Join(err, r.Close()); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
	}
	return nil
}

// prune deletes this app's backups older than keep, but never its newest.
func prune(dir, app string, keep time.Duration, now time.Time) error {
	entries, err := os.ReadDir(dir) // sorted by name, so oldest first
	if err != nil {
		return err
	}
	var ours []string
	var errs []error
	for _, e := range entries {
		// Left by a backup that was cut off (a power cut, say).
		if name, ok := strings.CutSuffix(e.Name(), ".partial"); ok {
			if at, ours := madeAt(app, name); ours && now.Sub(at) > 24*time.Hour {
				errs = append(errs, os.Remove(filepath.Join(dir, e.Name())))
			}
			continue
		}
		if _, ok := madeAt(app, e.Name()); ok && e.Type().IsRegular() {
			ours = append(ours, e.Name())
		}
	}
	for i, name := range ours {
		if at, _ := madeAt(app, name); i < len(ours)-1 && now.Sub(at) > keep {
			errs = append(errs, os.Remove(filepath.Join(dir, name)))
		}
	}
	return errors.Join(errs...)
}

// copyInto puts a copy of src into dir, complete or not at all.
func copyInto(src, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeWhole(filepath.Join(dir, filepath.Base(src)), in, "")
}

// writeWhole streams r to a temporary file and moves it to dst if it's all
// there (and matches the checksum, if one is given).
func writeWhole(dst string, r io.Reader, sum string) error {
	tmp := dst + ".partial"
	defer os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), r); err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); sum != "" && got != sum {
		return errors.New("it arrived damaged (wrong checksum)")
	}
	return os.Rename(tmp, dst)
}
