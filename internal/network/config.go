package network

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

const (
	denyClosed      = networkDenial("network mode is closed")
	denyDestination = networkDenial("invalid destination")
	denyUDP443      = networkDenial("UDP port 443 requires open mode")
	denyInterfaces  = networkDenial("host interface check failed")
)

type networkDenial string

type Config struct {
	Mode          string              `yaml:"mode"`
	Default       string              `yaml:"default"`
	Allow         []string            `yaml:"allow"`
	Deny          []string            `yaml:"deny"`
	Credentials   CredentialSelection `yaml:"credentials"`
	AllowLoopback bool                `yaml:"allow_loopback"`
	AllowLAN      bool                `yaml:"allow_lan"`
	Ports         []string            `yaml:"ports"`
}

type networkPolicy struct {
	mode          string
	guestAddress6 netip.Addr
	defaultAllow  bool
	allow         []netip.Prefix
	deny          []netip.Prefix
	allowDomains  map[string]struct{}
	denyDomains   map[string]struct{}
	dns           *dnsCache
	allowLoopback bool
	allowLAN      bool
	inspectHTTPS  bool
	local         networkLocalAccess
}

func (reason networkDenial) Error() string {
	return string(reason)
}

func (reason networkDenial) Is(target error) bool {
	return target == errNetworkDenied
}

func (policy *networkPolicy) checkAddress(address netip.Addr) error {
	address = address.Unmap()

	if policy.mode == "closed" {
		return denyClosed
	}

	if !address.IsValid() {
		return denyDestination
	}

	// DNS and published replies are handled inside the gateway. Never dial
	// overlapping host or VPN addresses, even when LAN access is enabled.
	if address == dnsAddress || address == guestAddress4 || address == publishAddress || address == policy.guestAddress6 {
		return networkDenial("reserved for the guest network")
	}

	err := policy.checkLocal(address)
	if err != nil {
		return err
	}

	if policy.mode == "open" {
		return nil
	}

	for _, prefix := range policy.deny {
		if prefix.Contains(address) {
			return networkDenial("explicit IP/CIDR deny rule")
		}
	}

	if policy.defaultAllow {
		return nil
	}

	for _, prefix := range policy.allow {
		if prefix.Contains(address) {
			return nil
		}
	}

	if policy.dns != nil && policy.dns.permits(address) {
		return nil
	}

	return networkDenial("default deny: no IP/CIDR allow rule or active DNS grant")
}

func (policy *networkPolicy) checkForward(destination netip.AddrPort, udp bool) error {
	if udp && destination.Port() == 443 && policy.mode != "open" {
		return denyUDP443
	}

	return policy.checkAddress(destination.Addr())
}

func (config Config) Validate() error {
	_, err := compileNetworkPolicy(config)
	if err != nil {
		return err
	}

	_, err = config.ResolvePorts()
	return err
}

func (config Config) InspectHTTPS() bool {
	return (config.Mode == "isolated" || config.Mode == "open") && (config.Credentials.AllOpenCode || len(config.Credentials.Providers) != 0)
}

func DefaultConfig() Config {
	return Config{Mode: "isolated", Default: "deny", Allow: []string{}, Deny: []string{}, Ports: []string{}}
}

func compileNetworkPolicy(config Config) (*networkPolicy, error) {
	if config.Mode != "open" && config.Mode != "isolated" && config.Mode != "closed" {
		return nil, errors.New("machine.network.mode must be open, isolated or closed")
	}

	if config.Default != "allow" && config.Default != "deny" {
		return nil, errors.New("machine.network.default must be allow or deny")
	}

	err := config.Credentials.validate()
	if err != nil {
		return nil, err
	}

	allow, allowDomains, err := networkRules(config.Allow)
	if err != nil {
		return nil, fmt.Errorf("machine.network.allow: %w", err)
	}

	deny, denyDomains, err := networkRules(config.Deny)
	if err != nil {
		return nil, fmt.Errorf("machine.network.deny: %w", err)
	}

	return &networkPolicy{
		mode:          config.Mode,
		defaultAllow:  config.Default == "allow",
		allow:         allow,
		deny:          deny,
		allowDomains:  allowDomains,
		denyDomains:   denyDomains,
		allowLoopback: config.AllowLoopback,
		allowLAN:      config.AllowLAN,
		inspectHTTPS:  config.InspectHTTPS(),
	}, nil
}

func networkRules(values []string) ([]netip.Prefix, map[string]struct{}, error) {
	if len(values) > 4096 {
		return nil, nil, errors.New("at most 4096 IP/CIDR/domain rules are supported")
	}

	prefixes := make([]netip.Prefix, 0, len(values))
	domains := make(map[string]struct{}, len(values))

	for _, value := range values {
		address, err := netip.ParseAddr(value)
		if err == nil {
			if address.Zone() != "" {
				return nil, nil, fmt.Errorf("scoped IP address %q is unsupported", value)
			}

			address = address.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(address, address.BitLen()))

			continue
		}

		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix.Addr().Is4In6() || prefix != prefix.Masked() {
			domain, valid := networkDomain(value)
			if !valid {
				return nil, nil, fmt.Errorf("%q must be an IP address, canonical IPv4/IPv6 CIDR or exact ASCII domain name", value)
			}

			domains[domain] = struct{}{}

			continue
		}

		prefixes = append(prefixes, prefix)
	}

	return prefixes, domains, nil
}

func networkDomain(value string) (string, bool) {
	value = strings.TrimSuffix(value, ".")
	if len(value) == 0 || len(value) > 253 {
		return "", false
	}

	hasLetter := false

	for label := range strings.SplitSeq(value, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}

		for _, character := range label {
			letter := character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
			if !letter && (character < '0' || character > '9') && character != '-' && character != '_' {
				return "", false
			}

			hasLetter = hasLetter || letter
		}
	}

	return strings.ToLower(value), hasLetter
}
