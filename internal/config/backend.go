package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"gopkg.in/yaml.v3"
)

func prepareBackendSave(path string, backend model.Backend) (before, after []byte, exists bool, err error) {
	if backend != model.Homebrew && backend != model.Malt {
		return nil, nil, false, fmt.Errorf("invalid backend %q", backend)
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, nil, false, errors.New("config path must be clean and absolute")
	}
	before, err = os.ReadFile(path)
	exists = err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, false, err
	}
	if !exists {
		if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return nil, nil, false, fmt.Errorf("cannot create config at %s", path)
		}
	}
	if !exists {
		after = []byte("backend: " + string(backend) + "\n")
	} else {
		decoder := yaml.NewDecoder(bytes.NewReader(before))
		var doc yaml.Node
		err = decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			after = bytes.Clone(before)
			if len(after) > 0 && after[len(after)-1] != '\n' {
				after = append(after, '\n')
			}
			after = append(after, []byte("backend: "+string(backend)+"\n")...)
		} else if err != nil {
			return nil, nil, false, err
		} else {
			if len(doc.Content) != 1 {
				return nil, nil, false, errors.New("config must be a mapping")
			}
			root := doc.Content[0]
			if err = validateMapping(root, "", configSchema); err != nil {
				return nil, nil, false, err
			}
			var extra yaml.Node
			if err = decoder.Decode(&extra); !errors.Is(err, io.EOF) {
				return nil, nil, false, errors.New("config must contain one YAML document")
			}
			changed := false
			found := false
			for i := 0; i < len(root.Content); i += 2 {
				if root.Content[i].Value == "backend" {
					found = true
					if root.Content[i+1].Value != string(backend) {
						root.Content[i+1].Value = string(backend)
						changed = true
					}
					break
				}
			}
			if !found {
				root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "backend"}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: string(backend)})
				changed = true
			}
			if !changed {
				after = bytes.Clone(before)
			} else {
				var out bytes.Buffer
				encoder := yaml.NewEncoder(&out)
				encoder.SetIndent(2)
				if err = encoder.Encode(&doc); err != nil {
					return nil, nil, false, err
				}
				if err = encoder.Close(); err != nil {
					return nil, nil, false, err
				}
				after = out.Bytes()
			}
		}
	}
	// Validate the complete resulting configuration before publishing it.
	if _, err = parseConfig(path, after); err != nil {
		return nil, nil, false, fmt.Errorf("resulting config would be invalid: %w", err)
	}
	return before, after, exists, nil
}

// CheckBackendSave validates the complete configuration that SaveBackend would
// write without modifying the file.
func CheckBackendSave(path string, backend model.Backend) error {
	_, _, _, err := prepareBackendSave(path, backend)
	return err
}

// SaveBackend records the chosen default backend while preserving other YAML
// settings and comments. Existing files are replaced using a content check.
func SaveBackend(path string, backend model.Backend) error {
	before, after, exists, err := prepareBackendSave(path, backend)
	if err != nil {
		return err
	}
	if exists && bytes.Equal(before, after) {
		return nil
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if exists && before == nil {
		before = []byte{}
	}
	return manifest.Write(path, before, after)
}
