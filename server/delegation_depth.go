package server

// Delegation depth / fan-out accounting (架构层).
//
// These exist because the alternative to "no self-delegation at all" is not
// "unlimited". A solver that may hand a sub-problem to another solver is more
// capable; a solver that may do so recursively without bound turns one challenge
// into an exponential tree, each node burning its own model budget on a fragment
// of the same problem.
//
// The limits are deliberately generous in depth (4) and tight in fan-out (3), for
// this reason: depth is what a real sub-problem usually needs (split → the piece
// is itself two pieces), whereas breadth is where runaway trees live. A solver
// spawning five same-role children is almost always slicing one task five ways,
// which is what the parent was supposed to do itself.
const (
	maxSelfDelegationDepth    = 4
	maxSelfDelegationSiblings = 3
)

// delegationDepth walks up the delegation chain and returns how many hops separate
// this conversation from its tree root. A root has depth 0.
//
// Bounded and cycle-safe: corrupt or cyclic history must not hang a tool call.
func (s *Server) delegationDepth(id int64) int {
	if s.m.pg == nil {
		return 0
	}
	depth := 0
	cur := id
	seen := map[int64]bool{id: true}
	for depth < 32 {
		var parent int64
		err := s.m.pg.QueryRow(`SELECT parent_id FROM conversation_delegations WHERE child_id=$1`, cur).Scan(&parent)
		if err != nil { // no row: this is the root
			break
		}
		if seen[parent] { // cycle: stop rather than loop
			break
		}
		seen[parent] = true
		cur = parent
		depth++
	}
	return depth
}

// activeChildCount counts this conversation's children that are still running.
//
// Only RUNNING children count toward the fan-out limit: completed or cancelled
// ones are history, and a parent that has already harvested three results should
// be free to spawn the next three.
func (s *Server) activeChildCount(parentID int64) int {
	if s.m.pg == nil {
		return 0
	}
	n := 0
	_ = s.m.pg.QueryRow(`SELECT COUNT(*) FROM conversation_delegations
		WHERE parent_id=$1 AND state='running'`, parentID).Scan(&n)
	return n
}
