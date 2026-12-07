package search

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/rules"
)

type searchOptions struct {
	CaseSensitive bool
	Conditions    []condition
	Terms         []string
}

// Search searches for a query in a fs.
func Search(ctx context.Context,
	fs afero.Fs, scope, query string, checker rules.Checker, found func(path string, f os.FileInfo) error) error {
	search := parseSearch(query)

	scope = filepath.ToSlash(filepath.Clean(scope))
	scope = path.Join("/", scope)

	return afero.Walk(fs, scope, func(fPath string, f os.FileInfo, _ error) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		fPath = filepath.ToSlash(filepath.Clean(fPath))
		fPath = path.Join("/", fPath)
		relativePath := strings.TrimPrefix(fPath, scope)
		relativePath = strings.TrimPrefix(relativePath, "/")

		if fPath == scope {
			return nil
		}

		if !checker.Check(fPath) {
			return nil
		}

		if !search.matches(fPath) {
			return nil
		}

		return found(relativePath, f)
	})
}

// matches reports whether fPath (a "/"-rooted, slash-separated path)
// satisfies the parsed search options: type/extension conditions first,
// then the name terms. With no conditions and no terms every path matches.
func (o *searchOptions) matches(fPath string) bool {
	if len(o.Conditions) > 0 {
		match := false

		for _, t := range o.Conditions {
			if t(fPath) {
				match = true
				break
			}
		}

		if !match {
			return false
		}
	}

	if len(o.Terms) > 0 {
		_, fileName := path.Split(fPath)
		if !o.CaseSensitive {
			fileName = strings.ToLower(fileName)
		}
		for _, term := range o.Terms {
			if !o.CaseSensitive {
				term = strings.ToLower(term)
			}
			if strings.Contains(fileName, term) {
				return true
			}
		}
		return false
	}

	return true
}
