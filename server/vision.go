package server

// Vision model wiring: the analyze_media tool sends images / video frames to a
// multimodal LLM. Which model is a setting (vision_profile_id → one of the LLM
// profiles), so the operator picks a vision-capable profile from the UI and the
// agent uses it only when media actually shows up.

import (
	"context"
	"log"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/vision"
)

// wireVision connects the agent's analyze_media tool to this server's profile
// store. A nil DB leaves the tool erroring clearly ("未配置视觉模型").
func wireVision(pg *db.DB) {
	if pg == nil {
		return
	}
	agent.VisionResolver = func(ctx context.Context) (vision.Config, bool) {
		v, ok, err := pg.GetSetting(settingVisionProfile)
		if err != nil || !ok {
			return vision.Config{}, false
		}
		id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || id <= 0 {
			return vision.Config{}, false
		}
		p, err := pg.ProfileByID(id)
		if err != nil || p == nil || strings.TrimSpace(p.APIKey) == "" {
			return vision.Config{}, false
		}
		return vision.Config{
			Format:  p.Format,
			BaseURL: p.BaseURL,
			APIKey:  p.APIKey,
			Model:   p.Model,
			Proxy:   p.Proxy,
		}, true
	}
}

// visionProfileID reads the configured vision profile id (0 = unset). The agent
// package cannot import this file, so VisionAvailable uses this callback.
var visionProfileSettingID = func(pg *db.DB) int64 {
	if pg == nil {
		return 0
	}
	v, ok, err := pg.GetSetting(settingVisionProfile)
	if err != nil || !ok {
		return 0
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if id < 0 {
		return 0
	}
	return id
}

// visionProfileID returns the configured vision profile id (0 = unset).
func (s *Server) visionProfileID() int64 {
	return visionProfileSettingID(s.m.pg)
}

// setVisionProfile stores the vision profile id (0 = disable).
func (s *Server) setVisionProfile(id int64) error {
	if id <= 0 {
		return s.m.pg.SetSetting(settingVisionProfile, "")
	}
	p, err := s.m.pg.ProfileByID(id)
	if err != nil {
		return err
	}
	if p == nil {
		return errNoSuchProfile
	}
	return s.m.pg.SetSetting(settingVisionProfile, strconv.FormatInt(id, 10))
}

// logVisionError surfaces a misconfigured vision profile without failing a run.
func logVisionError(where string, err error) {
	if err != nil {
		log.Printf("[vision] %s: %v", where, err)
	}
}
