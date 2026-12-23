package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type openCodeProviderConfiguration struct {
	Provider  map[string]openCodeProvider `json:"provider"`
	Providers map[string]openCodeProvider `json:"providers"`
}

type openCodeProvider struct {
	Options  openCodeProviderOptions `json:"options"`
	Settings openCodeProviderOptions `json:"settings"`
}

type openCodeProviderOptions struct {
	BaseURL *string `json:"baseURL"`
}

func loadOpenCodeBaseURLs() (map[string]string, error) {
	directory := os.Getenv("XDG_CONFIG_HOME")
	if directory == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}

		directory = filepath.Join(home, ".config")
	}

	workingDirectory, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	paths := []string{
		filepath.Join(directory, "opencode", "opencode.json"),
		filepath.Join(directory, "opencode", "opencode.jsonc"),
		filepath.Join(workingDirectory, "opencode.json"),
		filepath.Join(workingDirectory, "opencode.jsonc"),
	}

	baseURLs := make(map[string]string)

	for _, filename := range paths {
		err = mergeOpenCodeBaseURLs(baseURLs, filename, false)
		if err != nil {
			return nil, err
		}
	}

	filename := os.Getenv("OPENCODE_CONFIG")
	if filename != "" {
		err = mergeOpenCodeBaseURLs(baseURLs, filename, true)
		if err != nil {
			return nil, err
		}
	}

	return baseURLs, nil
}

func mergeOpenCodeBaseURLs(baseURLs map[string]string, filename string, required bool) error {
	data, err := readNetworkFile(filename, 1024*1024)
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

	for name, provider := range config.Provider {
		if provider.Options.BaseURL != nil {
			baseURLs[name] = *provider.Options.BaseURL
		}
	}

	for name, provider := range config.Providers {
		if provider.Settings.BaseURL != nil {
			baseURLs[name] = *provider.Settings.BaseURL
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
