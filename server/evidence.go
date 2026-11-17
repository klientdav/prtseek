package server

// Shared-evidence board wiring (架构层：信息共享，结论独立).
//
// Every agent in one delegation tree reads the same objective-observation log.
// Nothing writes conclusions into it — see agent/evidence.go for why.
//
// The table is created here rather than in schema.sql because it is created
// alongside conversation_delegations, which is also runtime DDL, and because the
// board is only meaningful for conversations.

import (
	"log"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

func wireEvidence(pg *db.DB) {
	if pg == nil {
		return
	}
	if err := pg.EnsureSharedEvidence(); err != nil {
		log.Printf("[evidence] create shared_evidence: %v", err)
	}
	// 任务夹（任务管理）的表在这里一并建：它与会话/委派表同属「会话层」，
	// 且只有当会话功能存在时才有意义。
	if err := pg.EnsureConvFolders(); err != nil {
		log.Printf("[folder] create conv_folders: %v", err)
	}
	agent.EvidenceStore = func() *db.DB { return pg }
	agent.ClueStore = func() *db.DB { return pg }
}
