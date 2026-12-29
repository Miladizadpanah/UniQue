// Package pgbundle bakes a relocatable PostgreSQL server tree into the panel
// executable via go:embed, as a single compressed tarball per architecture,
// and extracts it on first use.
//
// The panel's database engine is PostgreSQL. Bundling the server (instead of
// asking the host for a postgresql package) is what makes the SQLite ->
// PostgreSQL migration automatic on every host — including minimal images
// with no package manager access — and keeps one tested server version
// everywhere. The tarballs are produced at build time by
// build/postgres/build.sh from the pinned upstream release and are
// gitignored; a checkout without them still compiles and the panel simply
// runs on SQLite (see database.openConfiguredDatabase).
//
// Layout consumed by the go:embed below:
//
//	pg/<goarch>/postgres.tar.gz   trimmed relocatable PG tree (bin/lib/share)
package pgbundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"embed"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

//go:embed all:pg
var bundleFS embed.FS

// markerFile is written into the extraction directory after a complete
// extraction. Its presence (with the server binaries) is what makes a later
// boot skip the unpack instead of redoing ~100MB of writes.
const markerFile = ".pgbundle-ok"

//requiredBinaries are the server executables the panel drives; an extraction
// missing any of them is treated as incomplete and redone.
var requiredBinaries = []string{"postgres", "initdb", "pg_ctl"}

// HasPostgres reports whether this build carries a PostgreSQL tarball for the
// running architecture.
func HasPostgres() bool {
	f, err := bundleFS.Open("pg/" + runtime.GOARCH + "/postgres.tar.gz")
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// ExtractedOK reports whether destDir already holds a complete extraction:
// the marker from a finished unpack plus every required binary. A crash
// mid-extraction leaves files but no marker, so the next boot re-extracts
// instead of trusting a half-written tree.
func ExtractedOK(destDir string) bool {
	if _, err := os.Stat(filepath.Join(destDir, markerFile)); err != nil {
		return false
	}
	binDir := locateBinDir(destDir)
	if binDir == "" {
		return false
	}
	for _, name := range requiredBinaries {
		st, err := os.Stat(filepath.Join(binDir, name))
		if err != nil || st.IsDir() {
			return false
		}
	}
	return true
}

// locateBinDir finds the directory holding the server binaries inside an
// extracted tree. The tarball's first path component is stripped at
// extraction, so this is normally destDir/bin; the shallow walk keeps the
// reader honest if a future tarball ships a deeper layout.
func locateBinDir(destDir string) string {
	candidate := filepath.Join(destDir, "bin")
	if st, err := os.Stat(filepath.Join(candidate, "postgres")); err == nil && !st.IsDir() {
		return candidate
	}
	found := ""
	_ = filepath.Walk(destDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if info.IsDir() && info.Name() == "bin" {
			if st, serr := os.Stat(filepath.Join(path, "postgres")); serr == nil && !st.IsDir() {
				found = path
			}
		}
		return nil
	})
	return found
}

// BinDir returns the extracted tree's bin directory, or "" when no complete
// extraction is present.
func BinDir(destDir string) string {
	if !ExtractedOK(destDir) {
		return ""
	}
	return locateBinDir(destDir)
}

// ExtractTo unpacks this architecture's PostgreSQL tarball into destDir,
// stripping the tarball's top-level directory so destDir directly holds
// bin/, lib/ and share/. It is idempotent: a tree that ExtractedOK already
// passes for is left untouched. Returns the bin directory.
func ExtractTo(destDir string) (string, error) {
	if ExtractedOK(destDir) {
		return locateBinDir(destDir), nil
	}
	data, err := bundleFS.ReadFile("pg/" + runtime.GOARCH + "/postgres.tar.gz")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		rel, ok := stripFirstComponent(hdr.Name)
		if !ok {
			continue
		}
		target := filepath.Join(destDir, rel)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", err
			}
		case tar.TypeSymlink:
			// Only relative links are recreated: an absolute one points at
			// the build machine's tree and would be a dangling landmine.
			if filepath.IsAbs(hdr.Linkname) {
				continue
			}
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return "", err
			}
		case tar.TypeLink:
			// Hardlink to an entry already unpacked: copy its content.
			srcRel, ok := stripFirstComponent(hdr.Linkname)
			if !ok {
				continue
			}
			content, err := os.ReadFile(filepath.Join(destDir, srcRel))
			if err != nil {
				continue
			}
			if err := writeAtomically(target, content, fileMode(hdr)); err != nil {
				return "", err
			}
		case tar.TypeReg, tar.TypeRegA:
			content, err := io.ReadAll(tr)
			if err != nil {
				return "", err
			}
			if err := writeAtomically(target, content, fileMode(hdr)); err != nil {
				return "", err
			}
		}
	}
	binDir := locateBinDir(destDir)
	if binDir == "" {
		return "", os.ErrNotExist
	}
	if err := os.WriteFile(filepath.Join(destDir, markerFile), []byte("ok\n"), 0o644); err != nil {
		return "", err
	}
	return binDir, nil
}

// stripFirstComponent drops the tarball's top-level directory ("pgsql/..." or
// "postgresql-<ver>-<target>/...") and validates what remains stays inside
// the destination. Entries at the root itself (the top dir) and anything
// trying to escape via ".." are rejected.
func stripFirstComponent(name string) (string, bool) {
	name = strings.TrimPrefix(name, "./")
	parts := strings.Split(filepath.ToSlash(name), "/")
	if len(parts) < 2 {
		return "", false
	}
	rel := filepath.Clean(strings.Join(parts[1:], "/"))
	if rel == "." || rel == "" || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

func fileMode(hdr *tar.Header) os.FileMode {
	mode := os.FileMode(hdr.Mode) & 0o777
	if mode == 0 {
		return 0o644
	}
	return mode
}

// writeAtomically writes data to dest via a temp file + rename, the same
// pattern corebundle/backend use: a rename swaps in a fresh inode, so a
// re-extraction never truncates a file through a live mapping.
func writeAtomically(dest string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".new"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(dest, mode)
}
