// This file builds the network rules of a sandbox: what it can reach and what
// it can listen on.

package sandlock

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// NetworkPolicy is the part of the network rules that the operator sets. It
// applies to sandboxes with public egress. A sandbox with no egress gets no
// network at all.
type NetworkPolicy struct {
	// DenyPrivate blocks the ranges in privateRanges.
	DenyPrivate bool
	// DenyLoopback blocks the ranges in loopbackRanges.
	DenyLoopback bool
	// DenyExempt lists IP addresses and CIDR ranges that stay reachable inside
	// the denied ranges.
	DenyExempt []string
	// ExtraDeny lists more deny rules in the sandlock grammar.
	ExtraDeny []string
	// AllowBind lists the TCP ports a sandbox can listen on.
	AllowBind []string
}

// DefaultNetworkPolicy blocks private and loopback destinations.
func DefaultNetworkPolicy() NetworkPolicy {
	return NetworkPolicy{DenyPrivate: true, DenyLoopback: true}
}

// Validate reports every malformed entry of the policy in one error.
func (p NetworkPolicy) Validate() error {
	var errs []error
	for _, entry := range p.DenyExempt {
		if _, err := parsePrefixOrAddress(entry); err != nil {
			errs = append(errs, fmt.Errorf("deny exempt: %q is not an IP address or CIDR range", entry))
		}
	}
	for _, rule := range p.ExtraDeny {
		if err := validateDenyRule(rule); err != nil {
			errs = append(errs, fmt.Errorf("extra deny: %w", err))
		}
	}
	if err := validateBindPorts(p.AllowBind); err != nil {
		errs = append(errs, fmt.Errorf("allow bind: %w", err))
	}
	return errors.Join(errs...)
}

// privateRanges are destinations inside the deployment: Docker and
// Kubernetes service networks, cloud metadata, CGNAT, benchmark, multicast
// and reserved ranges, and the Azure platform address.
var privateRanges = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"168.63.129.16/32",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
}

// loopbackRanges reach the service API and everything else that listens on
// localhost in the container: sandlock makes no network namespace. A connect
// to an unspecified address goes to the local host on Linux, so those
// addresses are here too.
var loopbackRanges = []string{"127.0.0.0/8", "::1/128", "0.0.0.0/32", "::/128"}

// resolvConfPath is a variable so tests can use a fixture.
var resolvConfPath = "/etc/resolv.conf"

// Nameservers returns the resolver addresses from resolv.conf.
func Nameservers() []netip.Addr {
	data, err := os.ReadFile(resolvConfPath)
	if err != nil {
		return nil
	}
	return parseNameservers(string(data))
}

func parseNameservers(content string) []netip.Addr {
	var addresses []netip.Addr
	for line := range strings.SplitSeq(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		if address, err := netip.ParseAddr(fields[1]); err == nil {
			addresses = append(addresses, address.WithZone("").Unmap())
		}
	}
	return addresses
}

// NetRules returns the sandlock allow and deny rules of one sandbox. With
// blockEgress both are empty, which sandlock reads as no network.
//
// A deny rule wins over an allow rule in sandlock. So the resolvers cannot be
// allowed inside a denied range: their addresses are cut out of the range
// instead, and every port but 53 is denied on them.
func NetRules(policy NetworkPolicy, blockEgress bool, nameservers []netip.Addr) (allow, deny []string) {
	if blockEgress {
		return nil, nil
	}
	allow = []string{"*", "udp://*"}

	var ranges []netip.Prefix
	if policy.DenyPrivate {
		for _, r := range privateRanges {
			ranges = append(ranges, netip.MustParsePrefix(r))
		}
	}
	if policy.DenyLoopback {
		for _, r := range loopbackRanges {
			ranges = append(ranges, netip.MustParsePrefix(r))
		}
	}

	var exempt []netip.Prefix
	for _, entry := range policy.DenyExempt {
		if prefix, err := parsePrefixOrAddress(entry); err == nil {
			exempt = append(exempt, prefix)
		}
	}

	var resolvers []netip.Addr
	for _, nameserver := range nameservers {
		nameserver = nameserver.WithZone("").Unmap()
		if !slices.Contains(resolvers, nameserver) {
			resolvers = append(resolvers, nameserver)
		}
	}

	holes := slices.Clone(exempt)
	for _, resolver := range resolvers {
		holes = append(holes, netip.PrefixFrom(resolver, resolver.BitLen()))
	}
	for _, r := range ranges {
		for _, piece := range subtractPrefixes(r, holes) {
			deny = append(deny, piece.String())
		}
	}
	// A resolver hole opens the DNS port only. A hole for the whole address
	// would open every other listener there: the Docker resolver is on
	// 127.0.0.11, and a server bound to 0.0.0.0 answers on that address too.
	for _, resolver := range resolvers {
		if containsAddress(ranges, resolver) && !containsAddress(exempt, resolver) {
			deny = append(deny, formatEndpoint(resolver, portsExcept(53)))
		}
	}
	// A rule with no scheme is a TCP rule, so each rule is there for UDP too.
	for _, rule := range slices.Clone(deny) {
		deny = append(deny, "udp://"+rule)
	}
	deny = append(deny, policy.ExtraDeny...)
	return allow, deny
}

func containsAddress(prefixes []netip.Prefix, address netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

var (
	portsExceptMutex  sync.Mutex
	portsExceptByKeep = map[uint16]string{}
)

// portsExcept lists every port but keep, comma-separated: a sandlock deny
// rule takes a port list, not a range. The list is long, so it is kept.
func portsExcept(keep uint16) string {
	portsExceptMutex.Lock()
	defer portsExceptMutex.Unlock()
	if list, ok := portsExceptByKeep[keep]; ok {
		return list
	}
	var builder strings.Builder
	builder.Grow(6 * 65535)
	for port := 1; port <= 65535; port++ {
		if port == int(keep) {
			continue
		}
		if builder.Len() > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(strconv.Itoa(port))
	}
	list := builder.String()
	portsExceptByKeep[keep] = list
	return list
}

func formatEndpoint(address netip.Addr, ports string) string {
	if address.Is6() {
		return "[" + address.String() + "]:" + ports
	}
	return address.String() + ":" + ports
}

// subtractPrefixes returns prefix without the holes, as disjoint prefixes.
func subtractPrefixes(prefix netip.Prefix, holes []netip.Prefix) []netip.Prefix {
	remaining := []netip.Prefix{prefix}
	for _, hole := range holes {
		if hole.Addr().Is4() != prefix.Addr().Is4() {
			continue
		}
		var next []netip.Prefix
		for _, piece := range remaining {
			next = append(next, subtractOne(piece, hole)...)
		}
		remaining = next
	}
	return remaining
}

func subtractOne(prefix, hole netip.Prefix) []netip.Prefix {
	if !prefix.Overlaps(hole) {
		return []netip.Prefix{prefix}
	}
	if hole.Bits() <= prefix.Bits() {
		return nil
	}
	low, high := splitPrefix(prefix)
	return append(subtractOne(low, hole), subtractOne(high, hole)...)
}

// splitPrefix halves prefix into its two child prefixes.
func splitPrefix(prefix netip.Prefix) (low, high netip.Prefix) {
	bits := prefix.Bits() + 1
	low = netip.PrefixFrom(prefix.Addr(), bits)
	raw := prefix.Addr().AsSlice()
	raw[prefix.Bits()/8] |= 0x80 >> (prefix.Bits() % 8)
	highAddress, _ := netip.AddrFromSlice(raw)
	return low, netip.PrefixFrom(highAddress, bits)
}

func parsePrefixOrAddress(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		prefix, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		return prefix.Masked(), nil
	}
	address, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	address = address.WithZone("")
	return netip.PrefixFrom(address, address.BitLen()), nil
}

// validateDenyRule checks a rule against the sandlock deny grammar: an
// optional tcp or udp scheme, a literal IP address, CIDR range or "*", and
// optional ports. Host names are not allowed.
func validateDenyRule(rule string) error {
	rest := rule
	if scheme, after, found := strings.Cut(rest, "://"); found {
		if scheme != "tcp" && scheme != "udp" {
			return fmt.Errorf("%q: the scheme must be tcp or udp", rule)
		}
		rest = after
	}
	if rest == "" {
		return fmt.Errorf("%q: no target", rule)
	}
	if strings.HasPrefix(rest, "[") {
		inside, ports, found := strings.Cut(rest[1:], "]:")
		if !found {
			return fmt.Errorf("%q: malformed bracketed address", rule)
		}
		if _, err := parsePrefixOrAddress(inside); err != nil {
			return fmt.Errorf("%q: %q is not an IP address or CIDR range", rule, inside)
		}
		return validatePortList(rule, ports)
	}
	if rest == "*" {
		return nil
	}
	if _, err := parsePrefixOrAddress(rest); err == nil {
		return nil
	}
	separator := strings.LastIndex(rest, ":")
	if separator < 0 {
		return fmt.Errorf("%q: the target must be an IP address, a CIDR range or *", rule)
	}
	host, ports := rest[:separator], rest[separator+1:]
	if host != "*" {
		if _, err := parsePrefixOrAddress(host); err != nil {
			return fmt.Errorf("%q: the target must be an IP address, a CIDR range or *", rule)
		}
	}
	return validatePortList(rule, ports)
}

func validatePortList(rule, ports string) error {
	if ports == "*" {
		return nil
	}
	for port := range strings.SplitSeq(ports, ",") {
		number, err := strconv.Atoi(strings.TrimSpace(port))
		if err != nil || number < 1 || number > 65535 {
			return fmt.Errorf("%q: invalid port %q", rule, port)
		}
	}
	return nil
}

// validateBindPorts accepts "*" alone, or ports and port ranges.
func validateBindPorts(entries []string) error {
	for _, entry := range entries {
		if entry == "*" {
			if len(entries) > 1 {
				return errors.New(`"*" cannot be used with other entries`)
			}
			continue
		}
		for part := range strings.SplitSeq(entry, ",") {
			part = strings.TrimSpace(part)
			low, high, isRange := strings.Cut(part, "-")
			lowNumber, err := strconv.Atoi(low)
			if err != nil || lowNumber < 1 || lowNumber > 65535 {
				return fmt.Errorf("invalid port %q", part)
			}
			if !isRange {
				continue
			}
			highNumber, err := strconv.Atoi(high)
			if err != nil || highNumber > 65535 || highNumber < lowNumber {
				return fmt.Errorf("invalid port range %q", part)
			}
		}
	}
	return nil
}
