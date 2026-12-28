package git

import (
	"io/fs"
	"os"
	"path/filepath"
)

// layer combines dirs into a new directory in which a file of a later one
// replaces the file or directory at the same path in an earlier one. Regular
// files are hard links, so this costs no space.
//
// Symlinks are copied as they are. The renderer and the manifest loader reject
// those that leave the tree (SPEC R7.5), exactly as for a single path.
func layer(dirs []string) (string, error) {
	dir, err := os.MkdirTemp("", checkoutPrefix+"*")
	if err != nil {
		return "", wrapError(ReasonFetchFailed, err, "creating work directory")
	}
	if err := layerAll(dir, dirs); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func layerAll(dst string, dirs []string) error {
	for _, dir := range dirs {
		// The path itself may be a symlink within the repository.
		src, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return wrapError(ReasonFetchFailed, err, "resolving a config path")
		}
		info, err := os.Stat(src)
		if err != nil {
			return wrapError(ReasonFetchFailed, err, "accessing a config path")
		}
		// Walking a file finds nothing, and the workload would lose its config.
		if !info.IsDir() {
			return newError(ReasonPathNotFound, "path "+filepath.Base(dir)+" is a file, not a directory")
		}
		if err := layerOne(dst, src); err != nil {
			return wrapError(ReasonFetchFailed, err, "combining config paths")
		}
	}
	return nil
}

func layerOne(dst, src string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == src {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if d.Name() == ".git" && d.IsDir() {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			// Lstat: an earlier layer may have a symlink here. Writing through it
			// could leave the tree, so it is replaced like a file.
			if fi, err := os.Lstat(target); err == nil && fi.IsDir() {
				return nil
			}
			if err := os.RemoveAll(target); err != nil {
				return err
			}
			return os.Mkdir(target, 0o700)
		}
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return os.Link(p, target)
	})
}
