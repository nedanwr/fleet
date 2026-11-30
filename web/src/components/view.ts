import type { Html } from "@effect/ui/html"
import { Cause } from "effect"
import type { NodeStatus } from "../domain/Fleet.ts"

// How long ago an RFC 3339 time was, briefly: "12s", "5m", "3h", "2d".
export const ago = (iso: string | undefined, now: number = Date.now()): string => {
  if (iso === undefined) return ""
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000))
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.floor(s / 60)}m`
  if (s < 48 * 3600) return `${Math.floor(s / 3600)}h`
  return `${Math.floor(s / 86400)}d`
}

export const statusText = (node: NodeStatus): string =>
  node.online
    ? `Online for ${ago(node.since)}`
    : node.last_seen !== undefined
    ? `Offline, seen ${ago(node.last_seen)} ago`
    : "Never connected"

export const StatusDot = <M>(h: Html.H<M>, online: boolean) =>
  h.span.class("dot", online ? "online" : "offline").attr("aria-hidden", "true")

export const Badge = <M>(h: Html.H<M>, tone: "neutral" | "good" | "warn" | "danger") =>
  h.span.class("badge", tone)

export const formatTime = (iso: string): string => {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

export const platformOf = (node: NodeStatus): string => {
  const p = node.profile
  if (p === undefined) return ""
  return p.os_version ?? [p.os, p.arch].filter(Boolean).join("/")
}

// What went wrong in a failed query or command, for the user.
export const failureMessage = (cause: Cause.Cause<unknown>): string => {
  const error = Cause.squash(cause)
  if (typeof error === "object" && error !== null && "message" in error && typeof error.message === "string") {
    return error.message
  }
  return "Something went wrong talking to the plane."
}
