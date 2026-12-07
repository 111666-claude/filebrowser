package fbhttp

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/filebrowser/filebrowser/v2/archivetask"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/fileutils"
)

// archiveCreateInput is the parsed body/query of an async archive creation
// request. ResourcePath is the directory being archived (same semantics as
// the path component of /api/raw); Files are optional names relative to it
// (same semantics as the raw ?files= parameter).
type archiveCreateInput struct {
	ResourcePath string
	Files        []string
	Algo         string
	Name         string
}

// freezeArchiveManifest resolves the request against the authenticated user's
// scoped filesystem, applies the current permission rules, and returns the
// FROZEN manifest of archive entries plus the suggested download file name.
//
// The manifest is the contract the background worker executes: every later
// failure to read one of these exact entries fails the task. Unlike the
// streaming raw handler (which logs and skips traversal errors), freezing is
// strict so creation never snapshots a silently incomplete tree.
func freezeArchiveManifest(d *data, in archiveCreateInput) ([]archivetask.Entry, string, error) {
	algo := strings.ToLower(strings.TrimSpace(in.Algo))
	if algo == "" {
		algo = "zip"
	}
	if algo != "zip" && algo != "true" {
		return nil, "", &archiveBadRequestError{msg: "async archive tasks currently support only algo=zip"}
	}

	rootPath := slashClean(in.ResourcePath)

	rootInfo, err := files.NewFileInfo(&files.FileOptions{
		Fs:         d.user.Fs,
		Path:       rootPath,
		Modify:     d.user.Perm.Modify,
		Expand:     false,
		ReadHeader: d.server.TypeDetectionByHeader,
		Checker:    d,
	})
	if err != nil {
		return nil, "", err
	}
	if files.IsNamedPipe(rootInfo.Mode) {
		return nil, "", &archiveBadRequestError{msg: "named pipes cannot be archived"}
	}

	filenames, err := resolveArchiveFileNames(rootInfo.Path, in.Files)
	if err != nil {
		return nil, "", err
	}

	commonDir := fileutils.CommonPrefix(filepath.Separator, filenames...)

	var entries []archivetask.Entry
	for _, fname := range filenames {
		collected, err := collectManifestEntries(d, fname, commonDir, true)
		if err != nil {
			return nil, "", err
		}
		entries = append(entries, collected...)
	}

	// Stable order makes progress reporting and verification deterministic.
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Name != entries[j].Name {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].Source < entries[j].Source
	})

	name := archiveDownloadName(in.Name, rootInfo, d, commonDir, len(filenames) > 1)
	return entries, name, nil
}

type archiveBadRequestError struct{ msg string }

func (e *archiveBadRequestError) Error() string { return e.msg }

// resolveArchiveFileNames turns the optional relative file names into
// fs-relative source paths. With no names the resource root itself is used.
func resolveArchiveFileNames(rootPath string, names []string) ([]string, error) {
	if len(names) == 0 {
		return []string{rootPath}, nil
	}
	out := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		// slashClean ensures the name is root-relative and lexically cleaned;
		// filepath.Join then anchors it under the resource directory.
		name = slashClean(name)
		out = append(out, filepath.Join(rootPath, name))
	}
	if len(out) == 0 {
		return []string{rootPath}, nil
	}
	return out, nil
}

// collectManifestEntries walks one frozen root and appends its archive
// entries. Explicit roots must pass the rule check; children blocked by rules
// are omitted (the manifest only ever contains permitted entries). Any
// filesystem error aborts the freeze.
func collectManifestEntries(d *data, path, commonPath string, explicit bool) ([]archivetask.Entry, error) {
	if !d.Check(path) {
		if explicit {
			return nil, os.ErrPermission
		}
		return nil, nil
	}

	info, err := d.user.Fs.Stat(path)
	if err != nil {
		return nil, err
	}

	var entries []archivetask.Entry

	if path != commonPath {
		archiveName := archiveEntryName(path, commonPath)
		if !archivetask.SafeArchiveName(archiveName) {
			return nil, &archiveBadRequestError{msg: "refusing unsafe archive entry name: " + archiveName}
		}
		entries = append(entries, archivetask.Entry{
			Source:  path,
			Name:    archiveName,
			IsDir:   info.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Mode:    uint32(info.Mode()),
		})
	}

	if info.IsDir() {
		f, err := d.user.Fs.Open(path)
		if err != nil {
			return nil, err
		}
		names, err := f.Readdirnames(0)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		sort.Strings(names)
		for _, name := range names {
			sub, err := collectManifestEntries(d, filepath.Join(path, name), commonPath, false)
			if err != nil {
				return nil, err
			}
			entries = append(entries, sub...)
		}
	}

	return entries, nil
}

// archiveEntryName computes the slash-separated name of path inside the
// archive, relative to commonPath. The backslash neutralization and traversal
// defense mirror http/raw.go's streaming archiver.
func archiveEntryName(path, commonPath string) string {
	name := strings.TrimPrefix(path, commonPath)
	name = strings.TrimPrefix(name, string(filepath.Separator))
	name = filepath.ToSlash(name)
	// A backslash is a legal POSIX filename character; rewriting it to "/"
	// could manufacture a zip-slip sequence. Neutralize it instead.
	name = strings.ReplaceAll(name, "\\", "_")
	return name
}

// archiveDownloadName derives the attachment file name, following the same
// conventions as rawDirHandler.
func archiveDownloadName(custom string, rootInfo *files.FileInfo, d *data, commonDir string, multi bool) string {
	if strings.TrimSpace(custom) != "" {
		name := filepath.Base(strings.TrimSpace(custom))
		if !strings.HasSuffix(strings.ToLower(name), ".zip") {
			name += ".zip"
		}
		return name
	}

	name := filepath.Base(commonDir)
	if name == "." || name == "" || name == string(filepath.Separator) {
		if rootInfo != nil && rootInfo.Name != "" {
			name = rootInfo.Name
		} else if actual, statErr := d.user.Fs.Stat("."); statErr == nil {
			name = actual.Name()
		} else {
			name = "archive"
		}
	}
	if multi {
		name = "_" + name
	}
	return name + ".zip"
}
