package network

import (
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
)

func (provider *networkProvider) permits(request *http.Request) bool {
	if !provider.generic {
		return apiCredentialDestination(provider.name, request)
	}

	endpoint := request.URL.Path
	if request.URL.RawPath != "" || request.URL.EscapedPath() != endpoint || !canonicalCredentialPath(endpoint) {
		return false
	}

	suffix, matches := strings.CutPrefix(endpoint, provider.basePath)
	return matches && (suffix == "" || suffix[0] == '/')
}

func genericNetworkProvider(name, baseURL string) (networkProvider, error) {
	if baseURL == "" {
		return networkProvider{}, fmt.Errorf("OpenCode provider %q: configure options.baseURL in host opencode.json or opencode.jsonc", name)
	}

	endpoint, err := url.Parse(baseURL)
	if err != nil {
		return networkProvider{}, fmt.Errorf("OpenCode provider %q: invalid options.baseURL", name)
	}

	host, validHost := networkDomain(endpoint.Hostname())
	validPort := endpoint.Port() == "" || endpoint.Port() == "443"
	validURL := endpoint.Scheme == "https" && endpoint.User == nil && endpoint.RawQuery == "" && !endpoint.ForceQuery && endpoint.Fragment == "" && !strings.Contains(baseURL, "#")
	validPath := endpoint.RawPath == "" && endpoint.EscapedPath() == endpoint.Path && canonicalCredentialPath(endpoint.Path)

	if !validHost || !validPort || !validURL || !validPath || strings.HasSuffix(endpoint.Host, ":") || strings.HasSuffix(endpoint.Hostname(), ".") {
		return networkProvider{}, fmt.Errorf("OpenCode provider %q: options.baseURL must be an HTTPS domain URL on port 443 with a canonical path and no user info, query or fragment", name)
	}

	return networkProvider{
		name:     name,
		host:     host,
		header:   "Authorization",
		bearer:   true,
		basePath: strings.TrimSuffix(endpoint.Path, "/"),
		generic:  true,
	}, nil
}

func canonicalCredentialPath(value string) bool {
	if value == "" || value == "/" {
		return true
	}

	// Reject aliases that an upstream server could normalize outside the configured base path.
	if !strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\%;\r\n\x00") {
		return false
	}

	return path.Clean(value) == strings.TrimSuffix(value, "/")
}
