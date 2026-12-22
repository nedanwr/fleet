import type { Html } from "@effect/ui/html"
import { Cause, Option } from "effect"
import { AsyncResult } from "effect/reactivity"
import type { NodeStatus } from "../domain/Fleet.ts"

export const isLocalDashboard = (): boolean => {
  const host = location.hostname
  return ["localhost", "::1", "[::1]"].includes(host) || /^127(\.\d{1,3}){3}$/.test(host)
}

// Elapsed time since an RFC 3339 timestamp, e.g. "12s", "5m", "3h", "1d 1h", "2d".
export const ago = (iso: string | undefined, now: number = Date.now()): string => {
  if (iso === undefined) return ""
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000))
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.floor(s / 60)}m`
  const hours = Math.floor(s / 3600)
  if (hours < 24) return `${hours}h`
  const rest = hours % 24
  return `${Math.floor(hours / 24)}d` + (rest ? ` ${rest}h` : "")
}

export const PlaneHostTag = <M>(h: Html.H<M>) =>
  h.span.class("tag", "plane-tag").attr("title", "Runs the plane").children("plane")

export const elevationItems = [
  { value: "always", label: "Always allowed", help: "Elevated commands run without asking." },
  { value: "approve", label: "Approval required", help: "An admin on this machine must approve each command." },
  { value: "off", label: "Disabled", help: "Elevated commands are refused." }
]

export const elevationLabel = (value: string) => elevationItems.find((item) => item.value === value)?.label ?? value

export const statusText = (node: NodeStatus, stale: boolean): string => {
  if (node.online) return stale ? "Online at last update" : `Online for ${ago(node.since)}`
  if (node.last_seen === undefined) return "Never connected"
  return `${stale ? "Last seen" : "Offline, seen"} ${ago(node.last_seen)} ago`
}

export const StatusDot = <M>(h: Html.H<M>, online: boolean, stale: boolean) =>
  h.span.class("dot", stale ? "unknown" : online ? "online" : "offline").attr("aria-hidden", "true")

export const Badge = <M>(h: Html.H<M>, tone: "neutral" | "good" | "warn" | "danger") =>
  h.span.class("badge", tone)

export const formatTime = (iso: string): string => {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

export const bytes = (size: number) => {
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"]
  let i = 0
  while (size >= 1024 && i < units.length - 1) {
    size /= 1024
    i++
  }
  return `${Number(size.toFixed(1))} ${units[i]}`
}

export const sampleAge = (at: string | undefined, online: boolean) =>
  at === undefined ? "No sample yet" :
  !online || Date.now() - Date.parse(at) > 120_000 ? `Sample ${ago(at)} ago` : ""

// What went wrong in a failed query or command, for the user.
export const failureMessage = (cause: Cause.Cause<unknown>): string => {
  const error = Cause.squash(cause)
  if (typeof error === "object" && error !== null && "message" in error && typeof error.message === "string") {
    return error.message
  }
  return "Something went wrong talking to the plane."
}

export const downloadIcon = "M12 3v12m-5-5 5 5 5-5M3 15v5h18v-5"

export const Icon = <M>(h: Html.H<M>, d: string) =>
  h.svg.attrs({ viewBox: "0 0 24 24", "aria-hidden": "true" }).children(h.path.attr("d", d))

const emblems = [
  ["#80d6d6", "M2 16C7 16 7 5 15 5q5 0 7 5c-6-3-10 4-4 6M2 20q3 0 5-2 5 4 10 0 2 2 5 2"],
  ["#c5a2ef", "M5 12a7 7 0 1 0 14 0 7 7 0 1 0-14 0M5 12C-6 23 26 10 21 7q-1-1-4 0"],
  ["#e0e595", "M7 12a5 5 0 1 0 10 0 5 5 0 1 0-10 0M12 1v3m0 16v3M1 12h3m16 0h3M4 4l2 2m12 12 2 2M4 20l2-2M18 6l2-2"],
  ["#82b9f5", "M1 19 9 5l8 14ZM13 12l3-5 7 12h-6M6 11l3 2 3-2"],
  ["#ed9ecc", "M4 17C1 5 15 7 21 3c0 12-5 19-15 16M2 22l13-12"],
  ["#d8c5b4", "M14 2 4 14h7l-1 8 10-12h-7Z"]
] as const

const machineEmblem = (index: number) => emblems[index % emblems.length] ?? emblems[0]
export const machineColor = (index: number) => machineEmblem(index)[0]

export const MachineTile = <M>(h: Html.H<M>, index: number) => {
  const [color, path] = machineEmblem(index)
  return h.span.class("tile").style({ color }).children(Icon(h, path))
}

export const staleData = <A, E>(result: AsyncResult.AsyncResult<A, E>) =>
  AsyncResult.isFailure(result) ? Option.getOrUndefined(result.previousSuccess) : undefined

export const latest = <A, E>(result: AsyncResult.AsyncResult<A, E>) => staleData(result) ?? result

export const StaleNotice = <M>(h: Html.H<M>, result: AsyncResult.AsyncResult<unknown, unknown>) => {
  const stale = staleData(result)
  return stale !== undefined && h.p.class("banner", "warn").attr("role", "status").children(
    `Plane not answering. Last updated ${ago(new Date(stale.timestamp).toISOString())} ago.`
  )
}
