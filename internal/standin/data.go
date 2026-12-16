package standin

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MasonKimball05/homebase/internal/backup"
	"github.com/MasonKimball05/homebase/internal/quiet"
)

// A copy of an app's data travels as a zip whose entries are named by their
// place in the config's data list: "0" for a file, "0/sub/file" for a folder.
// The two machines keep the data in different places, under different names.

// Info identifies a copy.
type Info struct {
	// Version is a hash of the contents (a database's rows): the same data
	// has the same version on either machine.
	Version string `json:"version"`
	// Schema is a hash of the databases' table definitions ("" with none).
	// If it differs, the two machines run different versions of the app.
	Schema string `json:"schema"`
}

// pack copies the data (safe while the app runs) into a zip at dst.
func pack(ctx context.Context, data []string, dst string) (Info, error) {
	tmp := dst + ".partial"
	defer os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for i, root := range data {
		if err := packOne(ctx, zw, root, strconv.Itoa(i)); err != nil {
			return Info{}, err
		}
	}
	if err := errors.Join(zw.Close(), f.Sync(), f.Close()); err != nil {
		return Info{}, err
	}
	info, err := inspect(ctx, tmp, len(data))
	if err != nil {
		return Info{}, err
	}
	return info, os.Rename(tmp, dst)
}

func packOne(ctx context.Context, zw *zip.Writer, root, name string) error {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err = cmp.Or(err, ctx.Err()); err != nil {
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() || backup.BesideDatabase(p) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		from := p
		if db, err := backup.IsSQLite(p); err != nil {
			return err
		} else if db {
			if from, err = backup.Snapshot(ctx, p); err != nil {
				return err
			}
			defer os.Remove(from)
		}
		in, err := os.Open(from)
		if err != nil {
			return err
		}
		defer in.Close()
		w, err := zw.Create(path.Join(name, filepath.ToSlash(rel)))
		if err != nil {
			return err
		}
		_, err = io.Copy(w, in)
		return err
	})
}

// check refuses anything that isn't a plain copy of n data paths, so an
// archive can't write outside them.
func check(zr *zip.Reader, n int) error {
	kind := map[string]string{}
	for _, f := range zr.File {
		top, rest, nested := strings.Cut(f.Name, "/")
		i, err := strconv.Atoi(top)
		if err != nil || i < 0 || i >= n || strconv.Itoa(i) != top || !f.Mode().IsRegular() || nested && !filepath.IsLocal(filepath.FromSlash(rest)) || strings.ContainsAny(f.Name, "\\:") {
			return fmt.Errorf("unexpected entry %q", f.Name)
		}
		k := map[bool]string{true: "folder", false: "file"}[nested]
		if kind[top] != "" && (kind[top] != k || k == "file") {
			return fmt.Errorf("entry %q clashes with another", f.Name)
		}
		kind[top] = k
	}
	return nil
}

// inspect reads a whole copy, which also checks it against its checksums.
func inspect(ctx context.Context, p string, n int) (Info, error) {
	zr, err := zip.OpenReader(p)
	if err != nil {
		return Info{}, err
	}
	defer zr.Close()
	if err := check(&zr.Reader, n); err != nil {
		return Info{}, err
	}
	files := slices.Clone(zr.File)
	slices.SortFunc(files, func(a, b *zip.File) int { return strings.Compare(a.Name, b.Name) })
	version, schema, hasDB := sha256.New(), sha256.New(), false
	for _, f := range files {
		r, err := f.Open()
		if err != nil {
			return Info{}, err
		}
		content, err := io.ReadAll(r)
		if err = errors.Join(err, r.Close()); err != nil {
			return Info{}, fmt.Errorf("%s: %w", f.Name, err)
		}
		if strings.HasPrefix(string(content), "SQLite format 3\x00") && len(content) >= 100 {
			tables, rows, err := readDB(ctx, content)
			if err != nil {
				return Info{}, fmt.Errorf("%s: %w", f.Name, err)
			}
			hasDB = true
			fmt.Fprintf(schema, "%q %q\n", f.Name, tables)
			fmt.Fprintf(version, "%q %q %q\n", f.Name, tables, rows)
			continue
		}
		fmt.Fprintf(version, "%q %x\n", f.Name, sha256.Sum256(content))
	}
	info := Info{Version: hex.EncodeToString(version.Sum(nil))}
	if hasDB {
		info.Schema = hex.EncodeToString(schema.Sum(nil))
	}
	return info, nil
}

// readDB hashes a database's table definitions and its rows. The file itself
// won't do: it differs with the version of SQLite that wrote it, and some apps
// add and remove a row each time they start, which leaves traces.
func readDB(ctx context.Context, db []byte) (tables, rows string, err error) {
	f, err := os.CreateTemp("", "homebase-read-*.db")
	if err != nil {
		return "", "", err
	}
	defer func() {
		for _, side := range sides {
			_ = os.Remove(f.Name() + side)
		}
	}()
	_, err = f.Write(db)
	if err = errors.Join(err, f.Close()); err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, backup.Python(), "-c", readPy, f.Name())
	quiet.Hide(cmd)
	out, err := cmd.CombinedOutput()
	got := strings.Fields(string(out))
	if err != nil || len(got) != 2 {
		return "", "", fmt.Errorf("reading the database: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return got[0], got[1], nil
}

// Virtual tables are skipped: what they hold is in ordinary tables too.
// NOT INDEXED: in the table's own order, whatever indexes there are.
const readPy = `
import hashlib, sqlite3, sys
c = sqlite3.connect(sys.argv[1])
c.text_factory = bytes
if c.execute("PRAGMA quick_check").fetchone()[0] != b"ok": sys.exit("it's damaged")
tables, rows = hashlib.sha256(), hashlib.sha256()
every = c.execute("SELECT type, name, sql FROM sqlite_master ORDER BY type, name").fetchall()
for kind, name, sql in every:
    if not name.startswith(b"sqlite_"):
        tables.update(repr((kind, name, sql)).encode())
    if kind != b"table" or name.startswith(b"sqlite_stat") or (sql or b"").upper().startswith(b"CREATE VIRTUAL"):
        continue
    rows.update(repr(name).encode())
    for row in c.execute('SELECT * FROM "' + name.decode().replace('"', '""') + '" NOT INDEXED'):
        rows.update(repr(row).encode())
print(tables.hexdigest(), rows.hexdigest())`

const (
	incoming = ".homebase-incoming" // the new data, before it's moved in
	outgoing = ".homebase-outgoing" // the old data, until all of the new is in
	swapped  = ".homebase-swapped"  // beside the first: all of the new is in
)

// A database's side files belong to it: they would damage another one.
var sides = []string{"-wal", "-shm", "-journal", ""}

// replace puts a copy's contents in place of the data. The app must be
// stopped. Everything is unpacked next to where it goes before anything
// moves; if a move fails, or the power does (see repair), it's all undone.
func replace(copyPath string, data []string) (err error) {
	zr, err := zip.OpenReader(copyPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	if err := check(&zr.Reader, len(data)); err != nil {
		return err
	}
	if err := repair(data); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, repair(data)) }()
	got := map[string]bool{}
	for _, f := range zr.File {
		top, rest, _ := strings.Cut(f.Name, "/")
		i, _ := strconv.Atoi(top)
		if err := extract(f, filepath.Join(data[i]+incoming, filepath.FromSlash(rest))); err != nil {
			return err
		}
		got[top] = true
	}
	for i, d := range data {
		if !got[strconv.Itoa(i)] { // a folder with nothing in it
			if err := os.MkdirAll(d+incoming, 0o700); err != nil {
				return err
			}
		}
	}
	for _, d := range data {
		for _, side := range sides {
			if exists(d + side) {
				if err := rename(d+side, d+side+outgoing); err != nil {
					return err
				}
			}
		}
		if err := rename(d+incoming, d); err != nil {
			return err
		}
	}
	return os.WriteFile(data[0]+swapped, nil, 0o600)
}

// repair tidies up after replace. If it got to the end, the old data goes;
// if it was cut off, all the old data is put back.
func repair(data []string) error {
	var errs []error
	complete := exists(data[0] + swapped)
	for _, d := range data {
		errs = append(errs, os.RemoveAll(d+incoming))
		for _, side := range sides {
			switch old := d + side + outgoing; {
			case !exists(old):
			case complete:
				errs = append(errs, os.RemoveAll(old))
			default:
				errs = append(errs, rename(old, d+side))
			}
		}
	}
	if err := errors.Join(errs...); err != nil || !complete {
		return err
	}
	return os.Remove(data[0] + swapped)
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// rename waits a little if it has to: Windows can keep a file locked for a
// moment after the program using it has ended.
func rename(from, to string) error {
	if err := os.RemoveAll(to); err != nil {
		return err
	}
	var err error
	for range 20 {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

func extract(f *zip.File, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	return errors.Join(err, w.Sync(), w.Close())
}

// describe is a quick look at the data: if it's the same, nothing changed.
func describe(data []string) string {
	var b strings.Builder
	add := func(p string, info fs.FileInfo) {
		fmt.Fprintf(&b, "%q %d %d\n", p, info.Size(), info.ModTime().UnixNano())
	}
	for _, d := range data {
		for _, side := range sides[:3] {
			if info, err := os.Stat(d + side); err == nil {
				add(d+side, info)
			}
		}
		_ = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				if info, err := os.Stat(p); err == nil {
					add(p, info)
				}
			}
			return nil
		})
	}
	return b.String()
}
