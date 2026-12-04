package config

import (
	"fmt"
	"path/filepath"

	"github.com/flightctl/flightctl/api/core/v1beta1"
)

// AuthoredFiles indexes rendered ConfigProvider files by cleaned path.
type AuthoredFiles map[string]v1beta1.FileSpec

func NewAuthoredFiles(specs *[]v1beta1.ConfigProviderSpec) (AuthoredFiles, error) {
	if specs == nil {
		return nil, nil
	}
	files := make(AuthoredFiles)
	for _, spec := range *specs {
		if kind, err := spec.Type(); err != nil || kind != v1beta1.InlineConfigProviderType {
			return nil, fmt.Errorf("rendered config provider must be inline")
		}
		provider, err := spec.AsInlineConfigProviderSpec()
		if err != nil {
			return nil, fmt.Errorf("invalid rendered inline config provider")
		}
		for _, file := range provider.Inline {
			files[filepath.Clean(file.Path)] = file
		}
	}
	return files, nil
}

func (f AuthoredFiles) File(path string) (v1beta1.FileSpec, bool) {
	file, ok := f[filepath.Clean(path)]
	return file, ok
}

func (f AuthoredFiles) First(paths []string) (string, bool) {
	for _, path := range paths {
		if _, ok := f.File(path); ok {
			return path, true
		}
	}
	return "", false
}
