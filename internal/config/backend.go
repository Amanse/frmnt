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

// SaveBackend records the chosen default backend while preserving other YAML
// settings and comments. Existing files are replaced using a content check.
func SaveBackend(path string, backend model.Backend) error {
	if backend != model.Homebrew && backend != model.Malt {
		return fmt.Errorf("invalid backend %q", backend)
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("config path must be clean and absolute")
	}
	before, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !exists {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("cannot create config at %s", path)
		}
	}
	var after []byte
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
			return err
		} else {
			if len(doc.Content) != 1 {
				return errors.New("config must be a mapping")
			}
			root := doc.Content[0]
			if err = validateMapping(root, "", configSchema); err != nil {
				return err
			}
			var extra yaml.Node
			if err = decoder.Decode(&extra); !errors.Is(err, io.EOF) {
				return errors.New("config must contain one YAML document")
			}
			found := false
			for i := 0; i < len(root.Content); i += 2 {
				if root.Content[i].Value == "backend" {
					found = true
					if root.Content[i+1].Value == string(backend) {
						return nil
					}
					root.Content[i+1].Value = string(backend)
					break
				}
			}
			if !found {
				root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "backend"}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: string(backend)})
			}
			var out bytes.Buffer
			encoder := yaml.NewEncoder(&out)
			encoder.SetIndent(2)
			if err = encoder.Encode(&doc); err != nil {
				return err
			}
			if err = encoder.Close(); err != nil {
				return err
			}
			after = out.Bytes()
		}
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if exists && before == nil {
		before = []byte{}
	}
	return manifest.Write(path, before, after)
}
