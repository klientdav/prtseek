package traffic

import (
	"testing"
)

func rows(pairs ...string) [][2]string {
	out := make([][2]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, [2]string{pairs[i], pairs[i+1]})
	}
	return out
}

func TestNilMatcherAllowsAll(t *testing.T) {
	var m *scopeMatcher
	if !m.Allows("evil.example.com:443") {
		t.Fatal("nil matcher must allow everything (enforcement off)")
	}
}

func TestNoRowsAllowsAll(t *testing.T) {
	m := NewMatcher(1, nil)
	if !m.Allows("anything.example.net") {
		t.Fatal("a task with no scope rows is unconstrained")
	}
}

func TestSubdomainScope(t *testing.T) {
	m := NewMatcher(2, rows("subdomain", "a1b2.lab.example.net"))
	if !m.Allows("a1b2.lab.example.net:443") {
		t.Fatal("exact scope host must pass")
	}
	if !m.Allows("A1B2.LAB.EXAMPLE.NET") {
		t.Fatal("host matching is case-insensitive")
	}
	if m.Allows("example.net") {
		t.Fatal("root domain must not pass a subdomain-only scope")
	}
	if m.Allows("evil.example.net") {
		t.Fatal("unrelated host must be refused")
	}
}

func TestRootDomainScope(t *testing.T) {
	m := NewMatcher(3, rows("root_domain", "example.com"))
	if !m.Allows("example.com") {
		t.Fatal("root itself passes")
	}
	if !m.Allows("api.example.com:8080") {
		t.Fatal("subdomain of a root_domain scope passes")
	}
	if m.Allows("example.org") {
		t.Fatal("different TLD refused")
	}
	if m.Allows("notexample.com") {
		t.Fatal("suffix without dot boundary refused")
	}
}

func TestIPAndCIDRScope(t *testing.T) {
	m := NewMatcher(4, rows("ip", "10.0.188.136", "cidr", "192.168.88.0/24"))
	if !m.Allows("10.0.188.136:3000") {
		t.Fatal("scoped ip passes")
	}
	if !m.Allows("192.168.88.132") {
		t.Fatal("cidr member passes")
	}
	if m.Allows("192.168.89.1") {
		t.Fatal("outside cidr refused")
	}
	if m.Allows("8.8.8.8") {
		t.Fatal("random public ip refused")
	}
}

func TestLoopbackAlwaysAllowed(t *testing.T) {
	m := NewMatcher(5, rows("subdomain", "target.local"))
	if !m.Allows("127.0.0.1:8000") {
		t.Fatal("loopback always allowed (local challenge services)")
	}
	if !m.Allows("localhost") {
		t.Fatal("localhost always allowed")
	}
}

func TestNonNetworkRowsUnconstrained(t *testing.T) {
	m := NewMatcher(6, rows("company", "某公司", "keyword", "财务"))
	if !m.Allows("any.host.example") {
		t.Fatal("only prompt-level rows must not create a network deny-all")
	}
}

func TestMixedRowsConstrainNetwork(t *testing.T) {
	m := NewMatcher(7, rows("subdomain", "t.example.com", "keyword", "财务"))
	if m.Allows("other.example.com") {
		t.Fatal("mixed rows: network check still applies")
	}
	if !m.Allows("t.example.com") {
		t.Fatal("mixed rows: scoped host passes")
	}
}

func TestTaskID(t *testing.T) {
	m := NewMatcher(42, rows("subdomain", "x.example"))
	if m.TaskID() != 42 {
		t.Fatalf("TaskID = %d, want 42", m.TaskID())
	}
	var n *scopeMatcher
	if n.TaskID() != 0 {
		t.Fatal("nil matcher TaskID = 0")
	}
}
