"use client"

// Layout persistence for the chat page's resizable columns.
//
// WHY THIS FILE EXISTS: react-resizable-panels treats a NUMBER size as PIXELS and
// only a STRING as a percentage. The first version of this page passed
// `minSize={12}` / `defaultSize={18}` meaning percent — the library read them as
// 12px and 18px, which collapsed the sidebar to a sliver that could not be
// dragged back. The stored layout from that build is still in localStorage on any
// browser that loaded it, and replaying it restores the broken widths.
//
// So the persisted layout is validated before use: if any panel's share is
// implausible (a column below a few percent of the group), the entry is dropped
// and the defaults apply. This also covers a future accidental unit mistake.

import { useEffect, useMemo } from "react"

import { useDefaultLayout } from "react-resizable-panels"

/** Smallest share we will ever accept from storage, as a fraction of the group. */
const MIN_PLAUSIBLE = 0.02

function storageKey(id: string, panelIds: string[]): string {
  // Mirrors the library's own key format so we read the same entry it writes.
  return `react-resizable-panels:${[id, ...panelIds].join(":")}`
}

/**
 * Drops a persisted layout whose values cannot be a percentage split.
 *
 * The library stores layouts under several keys (one per panel-id combination),
 * so we inspect every entry that mentions our id and remove the ones that look
 * like pixel values or a collapsed column.
 */
function purgeImplausibleLayouts(id: string): void {
  if (typeof window === "undefined") return
  const prefix = `react-resizable-panels:${id}`
  const doomed: string[] = []
  for (let i = 0; i < localStorage.length; i++) {
    const key = localStorage.key(i)
    if (!key || !key.startsWith(prefix)) continue
    let raw: unknown
    try {
      raw = JSON.parse(localStorage.getItem(key) ?? "")
    } catch {
      doomed.push(key)
      continue
    }
    if (!raw || typeof raw !== "object") {
      doomed.push(key)
      continue
    }
    let plausible = true
    for (const value of Object.values(raw as Record<string, unknown>)) {
      // Shape written by the hook: { "<ids>": { layout: number[] } }
      const layout = (value as { layout?: unknown })?.layout
      if (Array.isArray(layout)) {
        const total = layout.reduce((sum: number, n: unknown) => sum + (typeof n === "number" ? n : 0), 0)
        if (total <= 0) {
          plausible = false
          break
        }
        // Each share is normalized against the total; a column under 2% of the
        // group is the signature of the px-as-percent bug.
        for (const n of layout) {
          if (typeof n === "number" && n / total < MIN_PLAUSIBLE && layout.length > 1) {
            plausible = false
            break
          }
        }
        if (!plausible) break
      } else if (Array.isArray(value)) {
        for (const n of value) {
          if (typeof n === "number" && n > 1 && n < MIN_PLAUSIBLE) {
            plausible = false
            break
          }
        }
        if (!plausible) break
      }
    }
    if (!plausible) doomed.push(key)
  }
  for (const key of doomed) localStorage.removeItem(key)
}

/**
 * useChatLayout is useDefaultLayout with a guard against layouts persisted by a
 * build that used pixel sizes.
 */
export function useChatLayout(id: string, panelIds: string[]) {
  // Purge before the hook reads storage, so a bad entry is never replayed.
  useMemo(() => purgeImplausibleLayouts(id), [id, panelIds])
  const layout = useDefaultLayout({ id, panelIds })
  // The hook reads storage during render; if a bad entry slipped through (e.g.
  // written by another tab), drop it once and let the defaults take over.
  useEffect(() => {
    purgeImplausibleLayouts(id)
  }, [id, panelIds])
  return layout
}

export { storageKey as chatLayoutStorageKey }
