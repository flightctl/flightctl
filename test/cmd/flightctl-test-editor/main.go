package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

func firstNonSpace(b []byte) byte {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return c
		}
	}
	return 0
}

func ensureMap(m map[string]any, key string) map[string]any {
	if v, ok := m[key]; ok {
		if mm, ok := v.(map[string]any); ok {
			return mm
		}
	}
	n := map[string]any{}
	m[key] = n
	return n
}

func editJSON(buf []byte, marker string) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(buf, &root); err != nil {
		return nil, err
	}
	md := ensureMap(root, "metadata")
	labels := ensureMap(md, "labels")
	labels["autotest-edit"] = marker
	return json.MarshalIndent(root, "", "  ")
}

func editYAML(buf []byte, marker string) ([]byte, error) {
	j, err := yaml.YAMLToJSON(buf)
	if err != nil {
		return nil, err
	}
	edited, err := editJSON(j, marker)
	if err != nil {
		return nil, err
	}
	y, err := yaml.JSONToYAML(edited)
	if err != nil {
		return nil, err
	}
	// YAML must not use tabs for indentation
	y = bytes.ReplaceAll(y, []byte("\t"), []byte("  "))
	return y, nil
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: editor <file> <marker>")
		os.Exit(2)
	}
	path := os.Args[1]
	marker := os.Args[2]

	buf, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read:", err)
		os.Exit(1)
	}
	var out []byte
	switch firstNonSpace(buf) {
	case '{':
		out, err = editJSON(buf, marker)
	case 0:
		err = errors.New("empty file")
	default:
		out, err = editYAML(buf, marker)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "edit:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(path, out, 0600); err != nil {
		fmt.Fprintln(os.Stderr, "write:", err)
		os.Exit(1)
	}
}
