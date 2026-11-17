// Scope enforcement (安全底座②): the recording proxy refuses requests to
// targets outside the active task's registered scope, turning the prompt-level
// set_constraints instruction into a network-layer hard boundary. The scope
// rows themselves stay in db.AssetStore (task_scope table); the Traffic side
// keeps only a compiled matcher that the server refreshes whenever a task's
// scope changes.
//
// Refused requests answer 403 with a short body and are NOT recorded — the
// proxy is a capture layer, and a blocked attempt is a policy event, not
// evidence. The body names the registered scope so the agent pivots instead of
// retrying variations.

package traffic

import (
	"fmt"
	"net"
	"strings"
	"sync"
)

// scopeMatcher checks one host:port against a task's registered scope.
// Zero value matches everything (enforcement off).
type scopeMatcher struct {
	mu       sync.Mutex
	taskID   int64
	hosts    map[string]bool   // exact hostnames (lowercased), from subdomain/root_domain scope
	wildcard map[string]bool   // root domains that also admit any subdomain
	nets     []*net.IPNet      // ip/cidr scope
	empty    bool              // scope rows exist but none constrain hosts → deny-all except loopback
}

// NewMatcher builds a matcher from (kind, value) pairs as returned by
// db.AssetStore.ListTaskScope. Domain rows admit the exact host; root_domain
// rows admit that domain and any of its subdomains; ip rows admit the single
// host; cidr rows admit the whole net. A task with NO rows is unconstrained —
// scope is an authorization boundary, not a capture filter, and a task the
// user never scoped (CTF local file work) must keep working.
func NewMatcher(taskID int64, rows [][2]string) *scopeMatcher {
	m := &scopeMatcher{taskID: taskID, hosts: map[string]bool{}, wildcard: map[string]bool{}}
	if len(rows) == 0 {
		m.empty = true
		return m
	}
	constraining := false
	for _, r := range rows {
		kind, value := strings.ToLower(strings.TrimSpace(r[0])), strings.TrimSpace(r[1])
		switch kind {
		case "subdomain":
			if value != "" {
				m.hosts[strings.ToLower(value)] = true
				constraining = true
			}
		case "root_domain":
			if value != "" {
				m.wildcard[strings.ToLower(value)] = true
				constraining = true
			}
		case "ip":
			if ip := net.ParseIP(value); ip != nil {
				m.nets = append(m.nets, singleHostNet(ip))
				constraining = true
			}
		case "cidr":
			if _, n, err := net.ParseCIDR(value); err == nil {
				m.nets = append(m.nets, n)
				constraining = true
			}
		case "company", "icp", "keyword":
			// Non-host scopes can't be checked at the network layer; they stay
			// prompt-level and do NOT make this matcher constraining.
		}
	}
	if !constraining {
		// Only non-network-checkable rows: keep unconstrained rather than
		// accidentally denying everything the agent legitimately needs.
		m.empty = true
		return m
	}
	return m
}

// singleHostNet wraps an IP as a /32 (v4) or /128 (v6) net.
func singleHostNet(ip net.IP) *net.IPNet {
	bits := 8 * len(ip)
	return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}
}

// Allows reports whether host:port may pass. Loopback is always allowed so the
// agent can reach local challenge services regardless of scope wording.
func (m *scopeMatcher) Allows(hostport string) bool {
	if m == nil {
		return true
	}
	host := hostOnly(hostport)
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || isLoopback(host) {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.empty {
		return true
	}
	if m.hosts[host] || m.wildcard[host] {
		return true
	}
	// wildcard: root_domain row admits subdomains (a.b.example.com ends with .example.com)
	for root := range m.wildcard {
		if strings.HasSuffix(host, "."+root) {
			return true
		}
	}
	ip := net.ParseIP(host)
	if ip != nil {
		for _, n := range m.nets {
			if n.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// TaskID identifies which task the matcher was built for (observability only).
func (m *scopeMatcher) TaskID() int64 {
	if m == nil {
		return 0
	}
	return m.taskID
}

func isLoopback(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// scope atomically swaps the active matcher (nil = enforcement off).
func (t *Traffic) SetScopeMatcher(m *scopeMatcher) { t.scope.Store(m) }

// activeScope returns the current matcher, nil when enforcement is off.
func (t *Traffic) activeScope() *scopeMatcher {
	return t.scope.Load()
}

// refusedBody is the 403 body returned for out-of-scope requests.
func refusedBody(matcher *scopeMatcher, host string) string {
	tid := matcher.TaskID()
	return fmt.Sprintf(
		"prtseek 平台管控：目标 %s 不在本任务(%d)登记的测试范围内，请求已被网络层拦截（非目标防御）。\r\n请把要测的目标用 add_task_scope 登记后重试，或转向已登记的目标。",
		host, tid,
	)
}
