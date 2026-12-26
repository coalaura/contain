package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type openCodeProviderConfiguration struct {
	Provider  map[string]json.RawMessage `json:"provider"`
	Providers map[string]json.RawMessage `json:"providers"`
}

type openCodeProvider struct {
	Options  openCodeProviderOptions `json:"options"`
	Settings openCodeProviderOptions `json:"settings"`
}

type openCodeProviderOptions struct {
	BaseURL *string `json:"baseURL"`
}

func (provider *openCodeProvider) decode(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}

	return json.Unmarshal(raw, provider)
}

func loadOpenCodeBaseURLs(stored map[string]networkAuth, workspace string) (map[string]string, error) {
	var baseURLs map[string]string

	for name, auth := range stored {
		if _, builtin := networkProviders[name]; builtin || auth.Type != "api" {
			continue
		}

		if baseURLs == nil {
			baseURLs = make(map[string]string, len(stored))
		}

		baseURLs[name] = ""
	}

	if baseURLs == nil {
		return nil, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	if workspace != "" {
		workspace, err = canonicalNetworkPath(workspace)
		if err != nil {
			return nil, err
		}
	}

	paths, override := openCodeConfigPaths(home)

	for _, filename := range paths {
		err = mergeOpenCodeBaseURLs(baseURLs, filename, workspace, false)
		if err != nil {
			return nil, err
		}
	}

	if override != "" {
		err = mergeOpenCodeBaseURLs(baseURLs, override, workspace, true)
		if err != nil {
			return nil, err
		}
	}

	return baseURLs, nil
}

func openCodeConfigPaths(home string) ([2]string, string) {
	directory := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(home, ".config")
	}

	paths := [2]string{
		filepath.Join(directory, "opencode", "opencode.json"),
		filepath.Join(directory, "opencode", "opencode.jsonc"),
	}

	return paths, os.Getenv("OPENCODE_CONFIG")
}

func mergeOpenCodeBaseURLs(baseURLs map[string]string, filename, workspace string, required bool) error {
	// A relative override or a symlink into the checkout gives the project control of the destination.
	if !filepath.IsAbs(filename) || workspace != "" && networkPathsContain(workspace, filename) {
		return errors.New("custom provider destinations require absolute host OpenCode config paths outside the workspace")
	}

	resolved, err := canonicalNetworkPath(filename)
	if err != nil || workspace != "" && networkPathsContain(workspace, resolved) {
		return errors.New("cannot resolve a trusted host OpenCode config outside the workspace")
	}

	data, err := readNetworkFile(resolved, 1024*1024)
	if !required && errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("read host OpenCode config %q: %w", filename, err)
	}

	err = normalizeOpenCodeJSON(data)
	if err != nil {
		return fmt.Errorf("invalid host OpenCode config %q", filename)
	}

	var config openCodeProviderConfiguration

	err = json.Unmarshal(data, &config)
	if err != nil {
		// Config may contain secrets; never include parser errors or source text.
		return fmt.Errorf("invalid host OpenCode config %q", filename)
	}

	for name := range baseURLs {
		var (
			legacy  openCodeProvider
			current openCodeProvider
		)

		legacyErr := legacy.decode(config.Provider[name])
		currentErr := current.decode(config.Providers[name])

		if legacyErr != nil || currentErr != nil {
			return fmt.Errorf("invalid host OpenCode config %q", filename)
		}

		if current.Settings.BaseURL != nil {
			baseURLs[name] = *current.Settings.BaseURL
		} else if legacy.Options.BaseURL != nil {
			baseURLs[name] = *legacy.Options.BaseURL
		}
	}

	return nil
}

func normalizeOpenCodeJSON(data []byte) error {
	var (
		quoted  bool
		escaped bool
	)

	// Replace comments in place so string contents and JSON token boundaries survive.
	for index := 0; index < len(data); index++ {
		character := data[index]

		if quoted {
			if escaped {
				escaped = false
			} else if character == '\\' {
				escaped = true
			} else if character == '"' {
				quoted = false
			}

			continue
		}

		if character == '"' {
			quoted = true

			continue
		}

		if character != '/' || index+1 == len(data) {
			continue
		}

		next := data[index+1]
		if next != '/' && next != '*' {
			continue
		}

		data[index] = ' '
		index++
		data[index] = ' '

		if next == '/' {
			for index+1 < len(data) && data[index+1] != '\r' && data[index+1] != '\n' {
				index++
				data[index] = ' '
			}

			continue
		}

		closed := false

		for index+1 < len(data) {
			index++
			end := data[index] == '*' && index+1 < len(data) && data[index+1] == '/'
			data[index] = ' '

			if end {
				index++
				data[index] = ' '
				closed = true

				break
			}
		}

		if !closed {
			return errors.New("unterminated JSON comment")
		}
	}

	quoted = false
	escaped = false

	for index, character := range data {
		if quoted {
			if escaped {
				escaped = false
			} else if character == '\\' {
				escaped = true
			} else if character == '"' {
				quoted = false
			}

			continue
		}

		if character == '"' {
			quoted = true

			continue
		}

		if character != ',' {
			continue
		}

		for next := index + 1; next < len(data); next++ {
			character = data[next]
			if character == ' ' || character == '\t' || character == '\r' || character == '\n' {
				continue
			}

			if character == '}' || character == ']' {
				for previous := index - 1; previous >= 0; previous-- {
					character = data[previous]
					if character == ' ' || character == '\t' || character == '\r' || character == '\n' {
						continue
					}

					if character == '{' || character == '[' {
						return errors.New("unexpected JSON comma")
					}

					break
				}

				data[index] = ' '
			}

			break
		}
	}

	return nil
}
