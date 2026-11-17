package server

// Scope enforcement wiring (安全底座②): keeps the recording proxy's scope
// matcher in sync with a task's registered scope rows. Scope changes (add /
// delete via UI or agent tool) and task start refresh the matcher; the proxy
// then refuses out-of-scope requests at the network layer (traffic/scope.go).
//
// Enforcement follows the ACTIVE task: the proxy is process-wide, so only one
// task's scope can be wired at a time — the most recently started/refreshed
// task wins. With a single active exploration task this is the intent; when
// several tasks run concurrently the last refresh simply re-points the fence,
// which the UI's task switch also does.

import (
	"log"
	"strconv"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

// refreshTrafficScope is the Manager-level entry Engine.Run calls at task start
// (Manager holds the traffic proxy and asset store, no Server needed).
func (m *Manager) refreshTrafficScope(taskID string) {
	tr := m.Traffic()
	as := m.Assets()
	if tr == nil || as == nil {
		return
	}
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return
	}
	rows, err := as.ListTaskScope(id)
	if err != nil {
		log.Printf("[scope] 读取任务 %s 范围失败，本次不更新代理限制: %v", taskID, err)
		return
	}
	tr.SetScopeMatcher(traffic.NewMatcher(id, dbScopeRows(rows)))
}

// refreshScopeMatcher is the Server-level entry the scope HTTP handlers and the
// agent add_task_scope callback call after a scope mutation.
func (s *Server) refreshScopeMatcher(taskID int64) {
	s.m.refreshTrafficScope(strconv.FormatInt(taskID, 10))
}

// dbScopeRows converts db.TaskScope rows into the (kind, value) pairs the
// traffic matcher consumes.
func dbScopeRows(rows []db.TaskScope) [][2]string {
	out := make([][2]string, 0, len(rows))
	for _, r := range rows {
		v := r.Value
		switch r.Kind {
		case "subdomain", "root_domain":
			if v == "" {
				v = r.Domain
			}
		case "ip", "cidr":
			if v == "" {
				v = r.Net
			}
		}
		out = append(out, [2]string{r.Kind, v})
	}
	return out
}
