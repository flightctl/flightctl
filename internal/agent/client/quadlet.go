package client

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/api/common"
	"github.com/flightctl/flightctl/internal/quadlet"
)

const (
	QuadletProjectLabelKey = "io.flightctl.quadlet.project"

	dropinExtension      = ".conf"
	quadletFileReadLimit = int64(1 << 20) // 1 MiB
)

type readFileFunc func(reader fileio.Reader, path string) ([]byte, error)

// mergeDropins loads and merges drop-in .conf files into the base unit using
// the reader's default file semantics.
func mergeDropins(reader fileio.Reader, baseDir string, filename string, unit *quadlet.Unit) error {
	return mergeDropinsWith(reader, baseDir, filename, unit, func(r fileio.Reader, path string) ([]byte, error) {
		return r.ReadFile(path)
	})
}

// mergeDropinsSafe loads drop-ins with type and size checks. It is used for
// files in user-controlled application directories.
func mergeDropinsSafe(reader fileio.Reader, baseDir string, filename string, unit *quadlet.Unit) error {
	return mergeDropinsWith(reader, baseDir, filename, unit, func(r fileio.Reader, path string) ([]byte, error) {
		return r.ReadFileInRoot(filepath.Dir(path), filepath.Base(path), quadletFileReadLimit)
	})
}

func mergeDropinsWith(reader fileio.Reader, baseDir string, filename string, unit *quadlet.Unit, readFile readFileFunc) error {
	dropins := quadlet.DropinDirectories(filename)
	dropinDirs := make([]string, 0, len(dropins))
	for _, dropinPath := range dropins {
		dropinDirs = append(dropinDirs, filepath.Join(baseDir, dropinPath))
	}

	dropinFiles := make(map[string]string)
	var dropinNames []string
	for _, dropinDir := range dropinDirs {
		entries, err := reader.ReadDir(dropinDir)
		// drop in dirs don't have to exist, but if they do, they must be processed
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("reading drop-in dir %q: %w", dropinDir, err)
		}

		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}

			dropinName := entry.Name()
			if filepath.Ext(dropinName) != dropinExtension {
				continue
			}

			// dropin dirs are processed in order of specificity. Therefore,
			// if a drop in with the same name has already been found, the current
			// one must be ignored.
			if _, ok := dropinFiles[dropinName]; ok {
				continue
			}

			dropinFiles[dropinName] = filepath.Join(dropinDir, dropinName)
			dropinNames = append(dropinNames, dropinName)
		}
	}

	if len(dropinFiles) == 0 {
		return nil
	}

	// sort the names in ascending order so that the highest priority items are applied
	// last which allows for proper overriding
	sort.Strings(dropinNames)
	for _, dropinName := range dropinNames {
		dropinPath := dropinFiles[dropinName]

		content, err := readFile(reader, dropinPath)
		if err != nil {
			return fmt.Errorf("reading drop-in file %q: %w", dropinPath, err)
		}

		dropIn, err := quadlet.NewUnit(content)
		if err != nil {
			return fmt.Errorf("parsing drop-in file %q: %w", dropinPath, err)
		}

		unit.Merge(dropIn)
	}

	return nil
}

// QuadletDefaultDependencies reports whether the Quadlet file enables Quadlet's
// implicit network dependencies. Drop-ins are merged before the lookup. Missing
// or unparseable values default to true, matching Quadlet's default.
func QuadletDefaultDependencies(reader fileio.Reader, dir, filename string) (bool, error) {
	content, err := reader.ReadFileInRoot(dir, filename, quadletFileReadLimit)
	if err != nil {
		return true, fmt.Errorf("reading quadlet file %q: %w", filename, err)
	}
	unit, err := quadlet.NewUnit(content)
	if err != nil {
		return true, fmt.Errorf("deserializing quadlet file %q: %w", filename, err)
	}
	if err := mergeDropinsSafe(reader, dir, filename, unit); err != nil {
		return true, fmt.Errorf("merging drop-ins for %q: %w", filename, err)
	}
	value, err := unit.Lookup("Quadlet", "DefaultDependencies")
	if err != nil {
		return true, nil
	}
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return true, nil
	}
	return enabled, nil
}

// ParseQuadletReferencesFromDir reads quadlet specs from the given directory.
// It returns a map where the key is the filename and the value is the parsed QuadletSpec.
func ParseQuadletReferencesFromDir(reader fileio.Reader, dir string) (map[string]*common.QuadletReferences, error) {
	quadlets := make(map[string]*common.QuadletReferences)

	entries, err := reader.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading directory %q: %w", dir, err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		filename := entry.Name()
		ext := filepath.Ext(filename)

		if _, ok := common.SupportedQuadletExtensions[ext]; !ok {
			continue
		}

		filePath := filepath.Join(dir, filename)
		content, err := reader.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("reading quadlet file %q: %w", filePath, err)
		}

		baseUnit, err := quadlet.NewUnit(content)
		if err != nil {
			return nil, fmt.Errorf("deserializing quadlet file %q: %w", filePath, err)
		}
		if err := mergeDropins(reader, dir, filename, baseUnit); err != nil {
			return nil, fmt.Errorf("merging drop-ins for %q: %w", filename, err)
		}

		mergedContents, err := baseUnit.Write()
		if err != nil {
			return nil, fmt.Errorf("serializing merged quadlet: %w", err)
		}
		spec, err := common.ParseQuadletReferences(mergedContents)
		if err != nil {
			return nil, fmt.Errorf("parsing quadlet spec from %q: %w", filePath, err)
		}

		quadlets[filename] = spec
	}

	if len(quadlets) == 0 {
		return nil, fmt.Errorf("%w in directory: %s", errors.ErrNoQuadletFile, dir)
	}

	return quadlets, nil
}
