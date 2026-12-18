package gitjob

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
)

// 手元の変更を VM に取り込むアーカイブでは、項目ごとに、VM の今の版がこの版と
// 同じときだけ書き換えることを PAX レコードで示す。VM 側も変えていたパスは
// 書き換えず、コマンドの後の反映で競合として扱う。削除は、ディレクトリの項目に
// importDeleteRecord を付けて表す。
const (
	importExpectRecord = "AVI.expect"
	importDeleteRecord = "AVI.delete"
)

// HostChange は、VM に取り込む手元の変更の 1 つ。
type HostChange struct {
	Path   string
	Change string // "added"、"edited"、"deleted"
}

// HostImport は、VM のコマンドの前に VM に取り込む手元の変更と、VM に送る
// アーカイブ。使い終えたら Close で作業用のファイルを消す。
type HostImport struct {
	Archive  string
	Changes  []HostChange
	dir      string
	versions map[string]fileVersion
}

func (h *HostImport) Close() error {
	return os.RemoveAll(h.dir)
}

// PrepareImport は、最後に手元と VM で一致した版（記録した版）から手元だけが
// 変えたパスを調べ、その手元の版を、VM に送るアーカイブに書く。対象と除外は
// 検証用のコピーと同じ。競合として保留中のパスは含めない。変更がなければ
// nil を返す。作業用のディレクトリは dir の下に作る。
func (m *Mirror) PrepareImport(ctx context.Context, dir string) (_ *HostImport, err error) {
	work, err := os.MkdirTemp(dir, "import-")
	if err != nil {
		return nil, err
	}
	imp := &HostImport{Archive: filepath.Join(work, "import.tar"), dir: work, versions: make(map[string]fileVersion)}
	defer func() {
		if err != nil || len(imp.Changes) == 0 {
			os.RemoveAll(work)
		}
	}()
	snapshotPath := filepath.Join(work, "host.tar")
	omitted, err := m.SnapshotWorktree(ctx, snapshotPath)
	if err != nil {
		return nil, err
	}
	// 送るのは変わったファイルだけなので、作業ツリー全体の写しは書き終えたら消す。
	defer os.Remove(snapshotPath)
	snapshot, err := os.Open(snapshotPath)
	if err != nil {
		return nil, err
	}
	defer snapshot.Close()
	entries, err := readMirrorArchive(ctx, snapshot, m.excludes)
	if err != nil {
		return nil, err
	}
	root, err := os.Open(m.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var deletes, changes []string
	for name, e := range entries {
		if _, pending := m.pending[name]; !pending && m.base[name] != e.version {
			changes = append(changes, name)
		}
	}
	for name := range m.base {
		if _, listed := entries[name]; listed {
			continue
		}
		// 手元の無視対象の私的なファイル（手元の版を選んだもの）や、手元で入れ子の
		// リポジトリになったパスは、コピーにないだけで消えてはいない。
		if _, pending := m.pending[name]; pending || excludedFromSession(name, m.excludes) || excludedFromSession(name, omitted) {
			continue
		}
		exists, err := hostEntryExists(root, name)
		if err != nil {
			return nil, err
		}
		if !exists {
			deletes = append(deletes, name)
		}
	}
	if len(deletes)+len(changes) == 0 {
		return nil, ctx.Err()
	}
	// ファイルとディレクトリを置き換えられるよう、VM でも追加の前に削除する。
	sort.Sort(sort.Reverse(sort.StringSlice(deletes)))
	sort.Strings(changes)
	out, err := os.OpenFile(imp.Archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	writer := tar.NewWriter(out)
	err = func() error {
		for _, name := range deletes {
			if err := writer.WriteHeader(&tar.Header{
				Name: name, Typeflag: tar.TypeDir, Mode: 0o700, Format: tar.FormatPAX,
				PAXRecords: map[string]string{importDeleteRecord: "1", importExpectRecord: importVersion(m.base[name])},
			}); err != nil {
				return err
			}
			imp.Changes = append(imp.Changes, HostChange{Path: name, Change: "deleted"})
			imp.versions[name] = fileVersion{}
		}
		for _, name := range changes {
			e := entries[name]
			header := &tar.Header{
				Name: name, Format: tar.FormatPAX,
				PAXRecords: map[string]string{importExpectRecord: importVersion(m.base[name])},
			}
			if e.version.kind == tar.TypeSymlink {
				header.Typeflag, header.Mode, header.Linkname = tar.TypeSymlink, 0o777, e.version.target
			} else {
				header.Typeflag, header.Mode, header.Size = tar.TypeReg, int64(0o600|e.version.executable), e.size
			}
			if err := writer.WriteHeader(header); err != nil {
				return err
			}
			if header.Typeflag == tar.TypeReg {
				if _, err := io.Copy(writer, snapshotReader{ctx, io.NewSectionReader(snapshot, e.offset, e.size)}); err != nil {
					return err
				}
			}
			change := "edited"
			if m.base[name].kind == 0 {
				change = "added"
			}
			imp.Changes = append(imp.Changes, HostChange{Path: name, Change: change})
			imp.versions[name] = e.version
		}
		return nil
	}()
	if err := errors.Join(err, writer.Close(), out.Close()); err != nil {
		imp.Changes = nil
		return nil, fmt.Errorf("write host import archive: %w", err)
	}
	if err := ctx.Err(); err != nil {
		imp.Changes = nil
		return nil, err
	}
	return imp, nil
}

// FinishImport は、VM が書き込んだパスの手元の版を、手元と VM で一致した版として
// 記録する。refused は Changes と同じ順で、VM が書き込まなかった項目を示す。
func (m *Mirror) FinishImport(imp *HostImport, refused []bool) {
	for i, c := range imp.Changes {
		if i < len(refused) && refused[i] {
			continue
		}
		v := imp.versions[c.Path]
		m.record(c.Path, v, v.kind != 0)
	}
}

// ImportsHostVersion は、name の手元の版を、次の取り込みで VM へ送りうるかを
// 返す。同期から外したパスや、まだ共有していない無視対象のファイルは送らない。
func (m *Mirror) ImportsHostVersion(ctx context.Context, name string) (bool, error) {
	if excludedSnapshotPath(name) || excludedFromSession(name, m.excludes) {
		return false, nil
	}
	root, err := os.Open(m.root)
	if err != nil {
		return false, err
	}
	defer root.Close()
	// 手元の入れ子のリポジトリの中は、PrepareImport もスナップショットから外す。
	parent, err := mirrorParent(root, name, false)
	if errors.Is(err, errNestedCheckout) {
		return false, nil
	}
	if err == nil && parent != root {
		parent.Close()
	}
	if m.published[name] {
		return true, nil
	}
	exists, err := hostEntryExists(root, name)
	if err != nil {
		return false, err
	}
	if !exists {
		// PrepareImport と同じく、記録した版のあるパスが手元になければ、削除を
		// 取り込む。
		_, recorded := m.base[name]
		return recorded, nil
	}
	// 手元の作業ツリーのスナップショットは、共有していない無視対象のファイルを
	// 含めない。
	ignored, err := m.ignored(ctx, name)
	return !ignored, err
}

// importVersion は、取り込むアーカイブで、VM に求める今の版を表す。
func importVersion(v fileVersion) string {
	switch v.kind {
	case 0:
		return "none"
	case tar.TypeSymlink:
		return fmt.Sprintf("link %x", v.target)
	default:
		return fmt.Sprintf("file %o %x", v.executable, v.digest)
	}
}
