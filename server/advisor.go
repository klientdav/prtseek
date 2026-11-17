package server

// Advisor model wiring: when a run is mechanically judged stuck, the engine asks
// a stronger model what to do next (see agent/advisor.go). Which model that is —
// a setting pointing at one of the LLM profiles — is the operator's choice here.
//
// Why a separate setting rather than "the active profile": the advisor's whole
// value comes from being a DIFFERENT, stronger model than the one that got stuck.
// Defaulting it to the active profile would make the consult return the same
// reasoning that produced the dead end.

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/advisor"
	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// errNoSuchProfile is returned when a settings write names a profile that does
// not exist.
var errNoSuchProfile = errors.New("所选模型配置不存在")

// wireAdvisor resolves the current profile through the server's shared provider
// cache. That cache is invalidated on profile edits/deletes, so settings never
// retain a stale provider snapshot here.
func wireAdvisor(pg *db.DB, providerForProfile func(id int64) (llm.Provider, agent.Config, bool)) {
	if pg == nil || providerForProfile == nil {
		return
	}
	advisorProbe = func(id int64) (advisor.Config, bool) { return advisorConfigFrom(pg, providerForProfile, id) }
	advisor.Resolver = func(ctx context.Context) (advisor.Config, bool) {
		id := advisorProfileFrom(pg)
		if id <= 0 {
			return advisor.Config{}, false
		}
		return advisorConfigFrom(pg, providerForProfile, id)
	}
}

// advisorProbe is the endpoint builder for explicit health checks. It shares the
// provider cache but never touches the consult budget.
var advisorProbe func(id int64) (advisor.Config, bool)

func advisorProfileFrom(pg *db.DB) int64 {
	v, ok, err := pg.GetSetting(settingAdvisorProfile)
	if err != nil || !ok {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func advisorConfigFrom(pg *db.DB, providerForProfile func(id int64) (llm.Provider, agent.Config, bool), id int64) (advisor.Config, bool) {
	prov, cfg, ok := providerForProfile(id)
	if !ok || prov == nil {
		return advisor.Config{}, false
	}
	p, err := pg.ProfileByID(id)
	if err != nil || p == nil {
		return advisor.Config{}, false
	}
	return advisor.Config{Provider: prov, Model: cfg.Model, Label: p.Name + " · " + cfg.Model}, true
}

// advisorProfileID returns the configured judgement-model profile id (0 = unset).
func (s *Server) advisorProfileID() int64 {
	if s.m.pg == nil {
		return 0
	}
	v, ok, err := s.m.pg.GetSetting(settingAdvisorProfile)
	if err != nil || !ok {
		return 0
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if id < 0 {
		return 0
	}
	return id
}

// setAdvisorProfile stores the judgement-model profile id (0 = disable).
func (s *Server) setAdvisorProfile(id int64) error {
	if id <= 0 {
		return s.m.pg.SetSetting(settingAdvisorProfile, "")
	}
	// ProfileByID reports (nil, nil) for a missing row, so "no error" is not
	// "exists" — storing a dangling id would leave the setting looking configured
	// while every consult silently fails.
	p, err := s.m.pg.ProfileByID(id)
	if err != nil {
		return err
	}
	if p == nil {
		return errNoSuchProfile
	}
	return s.m.pg.SetSetting(settingAdvisorProfile, strconv.FormatInt(id, 10))
}
