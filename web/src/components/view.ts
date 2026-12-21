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

export const Icon = <M>(h: Html.H<M>, d: string) =>
  h.svg.attrs({ viewBox: "0 0 24 24", "aria-hidden": "true" }).children(h.path.attr("d", d))

const colors = [
  "#89d6b5", "#efdb79", "#c6cc80", "#82ced5", "#df9fba", "#bfa8e3", "#efbd72",
  "#aab2e4", "#93c5e4", "#9bd48b", "#f2a6ab", "#ef9381", "#ffa56e"
]

export const MachineTile = <M>(h: Html.H<M>, node: NodeStatus) => {
  let hash = 0
  for (const c of node.id) hash = (hash * 31 + c.charCodeAt(0)) >>> 0
  return h.span.class("tile").attr("aria-hidden", "true").style({ color: colors[hash % colors.length] })
    .children(node.hostname.charAt(0).toUpperCase())
}

export const Live = <M>(h: Html.H<M>) =>
  h.span.class("live").children(StatusDot(h, true), "Live",
    h.time(new Date().toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })))
