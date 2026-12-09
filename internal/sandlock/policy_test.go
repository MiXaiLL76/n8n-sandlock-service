package sandlock

import (
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func mustAddresses(t *testing.T, values ...string) []netip.Addr {
	t.Helper()
	var addresses []netip.Addr
	for _, value := range values {
		addresses = append(addresses, netip.MustParseAddr(value))
	}
	return addresses
}

// denies reports whether a plain prefix rule in deny covers address.
func denies(deny []string, address string) bool {
	target := netip.MustParseAddr(address)
	for _, rule := range deny {
		if prefix, err := netip.ParsePrefix(rule); err == nil && prefix.Contains(target) {
			return true
		}
	}
	return false
}

func TestNetRulesBlockEgressGivesNoNetwork(t *testing.T) {
	allow, deny := NetRules(DefaultNetworkPolicy(), true, mustAddresses(t, "127.0.0.11"))
	if allow != nil || deny != nil {
		t.Fatalf("allow = %v, deny = %v, want none", allow, deny)
	}
}

func TestNetRulesPublicDeniesInternalDestinations(t *testing.T) {
	allow, deny := NetRules(DefaultNetworkPolicy(), false, nil)
	if !slices.Equal(allow, []string{"*", "udp://*"}) {
		t.Fatalf("allow = %v", allow)
	}
	for _, address := range []string{
		"127.0.0.1", "10.1.2.3", "172.17.0.1", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "168.63.129.16", "::1", "::", "fd00::1", "fe80::1",
	} {
		if !denies(deny, address) {
			t.Errorf("%s is not denied", address)
		}
	}
	for _, address := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if denies(deny, address) {
			t.Errorf("%s is denied", address)
		}
	}
}

func TestNetRulesResolverHoleOpensPort53Only(t *testing.T) {
	_, deny := NetRules(DefaultNetworkPolicy(), false, mustAddresses(t, "127.0.0.11", "8.8.8.8"))
	if denies(deny, "127.0.0.11") {
		t.Fatal("the resolver address is in a denied range")
	}
	if !denies(deny, "127.0.0.12") || !denies(deny, "127.0.0.1") {
		t.Fatal("the hole is wider than the resolver address")
	}
	var portRule string
	for _, rule := range deny {
		if strings.HasPrefix(rule, "127.0.0.11:") {
			portRule = rule
		}
		if strings.HasPrefix(rule, "8.8.8.8:") {
			t.Fatal("a public resolver got a port rule")
		}
	}
	ports := strings.Split(strings.TrimPrefix(portRule, "127.0.0.11:"), ",")
	if len(ports) != 65534 || slices.Contains(ports, "53") || !slices.Contains(ports, "8080") {
		t.Fatalf("port rule has %d ports", len(ports))
	}
}

func TestNetRulesExemptAndExtraDeny(t *testing.T) {
	policy := DefaultNetworkPolicy()
	policy.DenyExempt = []string{"10.0.5.0/24"}
	policy.ExtraDeny = []string{"203.0.113.7:443"}
	_, deny := NetRules(policy, false, mustAddresses(t, "10.0.5.2"))
	if denies(deny, "10.0.5.9") {
		t.Error("the exempt range is denied")
	}
	if !denies(deny, "10.0.6.1") {
		t.Error("the range next to the exempt range is not denied")
	}
	for _, rule := range deny {
		if strings.HasPrefix(rule, "10.0.5.2:") {
			t.Error("a resolver in an exempt range got a port rule")
		}
	}
	if slices.Contains(deny, "udp://203.0.113.7:443") {
		t.Error("an extra deny rule was copied for UDP: the operator gives its scheme")
	}
	if deny[len(deny)-1] != "203.0.113.7:443" {
		t.Errorf("last rule = %q, want the extra deny rule", deny[len(deny)-1])
	}
}

func TestNetRulesDenyUDPToo(t *testing.T) {
	_, deny := NetRules(DefaultNetworkPolicy(), false, mustAddresses(t, "127.0.0.11"))
	for _, rule := range deny {
		if strings.HasPrefix(rule, "udp://") {
			continue
		}
		if !slices.Contains(deny, "udp://"+rule) {
			t.Fatalf("rule %.40q has no UDP rule", rule)
		}
	}
	if !slices.Contains(deny, "udp://10.0.0.0/8") {
		t.Fatal("no UDP rule for a private range")
	}
}

func TestNetRulesPolicySwitches(t *testing.T) {
	_, deny := NetRules(NetworkPolicy{DenyPrivate: true}, false, nil)
	if denies(deny, "127.0.0.1") || !denies(deny, "10.0.0.1") {
		t.Errorf("private only: %v", deny)
	}
	_, deny = NetRules(NetworkPolicy{}, false, mustAddresses(t, "127.0.0.11"))
	if len(deny) != 0 {
		t.Errorf("no deny switches: %v", deny)
	}
}

func TestSubtractPrefixes(t *testing.T) {
	pieces := subtractPrefixes(netip.MustParsePrefix("127.0.0.0/8"), []netip.Prefix{netip.MustParsePrefix("127.0.0.11/32")})
	if len(pieces) != 24 {
		t.Fatalf("got %d pieces, want 24", len(pieces))
	}
	for _, piece := range pieces {
		if piece.Contains(netip.MustParseAddr("127.0.0.11")) {
			t.Fatalf("%s contains the hole", piece)
		}
	}
	if got := subtractPrefixes(netip.MustParsePrefix("10.0.0.0/8"), []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}); got != nil {
		t.Fatalf("a covering hole left %v", got)
	}
	if got := subtractPrefixes(netip.MustParsePrefix("10.0.0.0/8"), []netip.Prefix{netip.MustParsePrefix("fc00::/7")}); len(got) != 1 {
		t.Fatalf("a hole of the other family changed the prefix: %v", got)
	}
}

func TestParseNameservers(t *testing.T) {
	got := parseNameservers("# comment\nnameserver 127.0.0.11\nsearch local\nnameserver fe80::1%eth0\nnameserver bad\noptions ndots:0\n")
	want := mustAddresses(t, "127.0.0.11", "fe80::1")
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestNameserversReadsFile(t *testing.T) {
	previous := resolvConfPath
	t.Cleanup(func() { resolvConfPath = previous })
	resolvConfPath = filepath.Join(t.TempDir(), "resolv.conf")
	if got := Nameservers(); got != nil {
		t.Fatalf("missing file gave %v", got)
	}
	if err := os.WriteFile(resolvConfPath, []byte("nameserver 10.96.0.10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Nameservers(); len(got) != 1 || got[0].String() != "10.96.0.10" {
		t.Fatalf("got %v", got)
	}
}

func TestNetworkPolicyValidate(t *testing.T) {
	valid := NetworkPolicy{
		DenyExempt: []string{"10.0.0.5", "10.1.0.0/16", "fd00::/8"},
		ExtraDeny:  []string{"*", "1.2.3.4", "1.2.3.0/24:443,8443", "udp://1.2.3.4:53", "[2001:db8::1]:443", "*:25", "tcp://*:*"},
		AllowBind:  []string{"8080", "3000-3010"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid policy: %v", err)
	}
	for name, policy := range map[string]NetworkPolicy{
		"exempt host name":   {DenyExempt: []string{"example.com"}},
		"deny host name":     {ExtraDeny: []string{"example.com:443"}},
		"deny bad scheme":    {ExtraDeny: []string{"icmp://1.2.3.4"}},
		"deny bad port":      {ExtraDeny: []string{"1.2.3.4:70000"}},
		"deny empty":         {ExtraDeny: []string{"tcp://"}},
		"bind star and port": {AllowBind: []string{"*", "80"}},
		"bind bad range":     {AllowBind: []string{"90-80"}},
		"bind not a number":  {AllowBind: []string{"http"}},
	} {
		if err := policy.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestPathWithin(t *testing.T) {
	for _, test := range []struct {
		path, root string
		want       bool
	}{
		{"/data/a", "/data/a", true},
		{"/data/a/b", "/data/a", true},
		{"/data/ab", "/data/a", false},
		{"/data", "/data/a", false},
		{"/data/a/../b", "/data/a", false},
	} {
		if got := PathWithin(test.path, test.root); got != test.want {
			t.Errorf("PathWithin(%q, %q) = %v", test.path, test.root, got)
		}
	}
}

func TestSpecDeniesAffinityChangeOnlyWhenPinned(t *testing.T) {
	if got := (Spec{}).extraDenySyscalls(); got != nil {
		t.Errorf("unpinned: %v", got)
	}
	if got := (Spec{CPUCores: []uint32{0}}).extraDenySyscalls(); !slices.Equal(got, []string{"sched_setaffinity"}) {
		t.Errorf("pinned: %v", got)
	}
}

func TestFormatMemoryMB(t *testing.T) {
	if got := FormatMemoryMB(512); got != "512M" {
		t.Errorf("got %q", got)
	}
	if got := FormatMemoryMB(0); got != "" {
		t.Errorf("got %q for no limit", got)
	}
}
