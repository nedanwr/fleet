import { Query } from "@effect/ui"
import { Schema } from "effect"

// The admin API's JSON. Go leaves out empty fields, so most are optional.

export const Profile = Schema.Struct({
  hostname: Schema.optionalKey(Schema.String),
  os: Schema.optionalKey(Schema.String),
  arch: Schema.optionalKey(Schema.String),
  os_version: Schema.optionalKey(Schema.String),
  kernel: Schema.optionalKey(Schema.String),
  cpus: Schema.optionalKey(Schema.Number),
  shell: Schema.optionalKey(Schema.String),
  software: Schema.optionalKey(Schema.String),
  run_as: Schema.optionalKey(Schema.String),
  elevation: Schema.optionalKey(Schema.String),
  elevation_locked: Schema.optionalKey(Schema.Boolean),
  workspace: Schema.optionalKey(Schema.String),
  package_managers: Schema.optionalKey(Schema.Array(Schema.String)),
  toolchains: Schema.optionalKey(Schema.Record(Schema.String, Schema.String)),
  services: Schema.optionalKey(Schema.Array(Schema.String))
})
export type Profile = typeof Profile.Type

export const NodeStatus = Schema.Struct({
  id: Schema.String,
  hostname: Schema.String,
  tailscale_id: Schema.String,
  key_fingerprint: Schema.String,
  online: Schema.Boolean,
  since: Schema.optionalKey(Schema.String),
  last_seen: Schema.optionalKey(Schema.String),
  paired_at: Schema.String,
  key_rotated_at: Schema.optionalKey(Schema.String),
  profile: Schema.optionalKey(Profile),
  tags: Schema.optionalKey(Schema.Array(Schema.String)),
  note: Schema.optionalKey(Schema.String),
  update_available: Schema.optionalKey(Schema.Boolean),
  // The node release the plane updates this node to. Node releases come
  // apart from the plane's, so it may be newer than the plane.
  update_target: Schema.optionalKey(Schema.String),
  newer_than_plane: Schema.optionalKey(Schema.Boolean)
})
export type NodeStatus = typeof NodeStatus.Type

export const NodeDisks = Schema.Struct({
  id: Schema.String,
  hostname: Schema.String,
  online: Schema.Boolean,
  at: Schema.optionalKey(Schema.String),
  stale: Schema.Boolean,
  disks: Schema.Array(Schema.Struct({
    path: Schema.String,
    total: Schema.Number,
    used: Schema.Number,
    free: Schema.Number,
    percent: Schema.Number
  }))
})

export const MetricWindow = Schema.Literals(["1h", "24h", "7d", "30d"])

const readings = {
  cpu: Schema.optionalKey(Schema.Number),
  mem_used: Schema.Number,
  net_in: Schema.Number,
  net_out: Schema.Number
}

export const NodeMetrics = Schema.Struct({
  at: Schema.optionalKey(Schema.String),
  latest: Schema.NullOr(Schema.Struct({
    ...readings,
    mem_total: Schema.Number,
    load: Schema.optionalKey(Schema.Array(Schema.Number)),
    disks: Schema.optionalKey(Schema.Array(Schema.Struct({
      path: Schema.String, total: Schema.Number, used: Schema.Number
    })))
  })),
  window: Schema.Number,
  step: Schema.Number,
  history: Schema.Array(Schema.Struct({
    ...readings,
    at: Schema.String,
    load1: Schema.optionalKey(Schema.Number)
  }))
})

export const DiskHistory = Schema.Struct({
  history: Schema.Array(Schema.Struct({
    at: Schema.String,
    disks: Schema.optionalKey(Schema.Array(Schema.Struct({
      path: Schema.String,
      used: Schema.Number
    })))
  }))
})

export const StorageResult = Schema.Struct({
  path: Schema.String,
  total: Schema.Number,
  entries: Schema.NullOr(Schema.Array(Schema.Struct({ name: Schema.String, size: Schema.Number }))),
  unreadable: Schema.Number,
  partial: Schema.Boolean,
  elevated: Schema.Boolean
})

export const AuditEntry = Schema.Struct({
  id: Schema.Number,
  at: Schema.String,
  via: Schema.String,
  tool: Schema.String,
  node_id: Schema.optionalKey(Schema.String),
  hostname: Schema.optionalKey(Schema.String),
  identity: Schema.optionalKey(Schema.String),
  elevated: Schema.optionalKey(Schema.Boolean),
  command: Schema.optionalKey(Schema.String),
  exit_code: Schema.optionalKey(Schema.Number),
  duration_ms: Schema.Number,
  error: Schema.optionalKey(Schema.String)
})
export type AuditEntry = typeof AuditEntry.Type

export const DashboardDevice = Schema.Struct({
  tailscale_id: Schema.String,
  login: Schema.String,
  name: Schema.String,
  allowed_at: Schema.optionalKey(Schema.String)
})
export type DashboardDevice = typeof DashboardDevice.Type

export const AutoScan = Schema.Struct({
  enabled: Schema.Boolean,
  every_minutes: Schema.Number
})

export const KeptScan = Schema.Struct({
  ...StorageResult.fields,
  disk: Schema.String,
  at: Schema.String
})

export const PlaneInfo = Schema.Struct({
  auto_scan: Schema.optionalKey(AutoScan),
  https: Schema.optionalKey(Schema.Struct({
    enabled: Schema.Boolean,
    serving: Schema.Boolean,
    error: Schema.optionalKey(Schema.String)
  })),
  id: Schema.String,
  url: Schema.optionalKey(Schema.String),
  mcp_url: Schema.optionalKey(Schema.String),
  version: Schema.String,
  local_node_id: Schema.optionalKey(Schema.String),
  executable: Schema.optionalKey(Schema.String),
  started_at: Schema.optionalKey(Schema.String)
})
export type PlaneInfo = typeof PlaneInfo.Type

// Which node release the plane hands out: its policy (latest, own, a
// pinned version, or "binaries" for --node-binaries) and the release per
// platform (os/arch).
export const NodeReleaseStatus = Schema.Struct({
  policy: Schema.String,
  targets: Schema.optionalKey(Schema.Record(Schema.String, Schema.String)),
  error: Schema.optionalKey(Schema.String)
})
export type NodeReleaseStatus = typeof NodeReleaseStatus.Type

// Whether a newer plane release is out, and whether the dashboard can
// install it (a release build that can restart itself).
export const PlaneUpdateStatus = Schema.Struct({
  version: Schema.String,
  latest: Schema.optionalKey(Schema.String),
  available: Schema.Boolean,
  checked_at: Schema.optionalKey(Schema.String),
  error: Schema.optionalKey(Schema.String),
  can_update: Schema.Boolean,
  reason: Schema.optionalKey(Schema.String),
  node: Schema.optionalKey(NodeReleaseStatus)
})
export type PlaneUpdateStatus = typeof PlaneUpdateStatus.Type

export const PlaneUpdateResult = Schema.Struct({
  from: Schema.String,
  to: Schema.optionalKey(Schema.String),
  trust: Schema.optionalKey(Schema.String),
  restarting: Schema.Boolean,
  node: Schema.optionalKey(Schema.String),
  warning: Schema.optionalKey(Schema.String),
  started_at: Schema.optionalKey(Schema.String)
})
export type PlaneUpdateResult = typeof PlaneUpdateResult.Type

export const Device = Schema.Struct({
  name: Schema.String,
  dns_name: Schema.optionalKey(Schema.String),
  os: Schema.optionalKey(Schema.String),
  online: Schema.Boolean,
  source: Schema.String,
  tailscale_id: Schema.optionalKey(Schema.String),
  node_id: Schema.optionalKey(Schema.String)
})
export type Device = typeof Device.Type

export const InstallJob = Schema.Struct({
  id: Schema.String,
  target: Schema.String,
  state: Schema.String,
  step: Schema.String,
  os: Schema.optionalKey(Schema.String),
  arch: Schema.optionalKey(Schema.String),
  node_id: Schema.optionalKey(Schema.String),
  error: Schema.optionalKey(Schema.String),
  log: Schema.String,
  started: Schema.String,
  finished: Schema.optionalKey(Schema.String)
})
export type InstallJob = typeof InstallJob.Type

export const InstallRequest = Schema.Struct({
  target: Schema.String,
  run_as: Schema.String,
  allow_root: Schema.Boolean
})
export type InstallRequest = typeof InstallRequest.Type

export const McpToken = Schema.Struct({
  id: Schema.String,
  name: Schema.String,
  created: Schema.String,
  last_used: Schema.optionalKey(Schema.String)
})
export type McpToken = typeof McpToken.Type

export const McpTokenCreated = Schema.Struct({
  id: Schema.String,
  name: Schema.String,
  token: Schema.String,
  url: Schema.optionalKey(Schema.String)
})
export type McpTokenCreated = typeof McpTokenCreated.Type

export const InstallCommands = Schema.Struct({
  sh: Schema.String,
  powershell: Schema.String
})
export type InstallCommands = typeof InstallCommands.Type

export const JoinToken = Schema.Struct({
  token: Schema.String,
  expires_at: Schema.String,
  pair_command: Schema.optionalKey(Schema.String),
  install: Schema.optionalKey(InstallCommands)
})
export type JoinToken = typeof JoinToken.Type

export const ElevationResult = Schema.Struct({
  elevation: Schema.String,
  locked: Schema.optionalKey(Schema.Boolean)
})
export type ElevationResult = typeof ElevationResult.Type

export const UpdateResult = Schema.Struct({
  from: Schema.String,
  to: Schema.optionalKey(Schema.String),
  restarting: Schema.Boolean,
  trust: Schema.optionalKey(Schema.String)
})
export type UpdateResult = typeof UpdateResult.Type

export const Elevation = Schema.Literals(["always", "approve", "off"])
export type Elevation = typeof Elevation.Type

export class ApiError extends Schema.TaggedError<ApiError>()("ApiError", {
  message: Schema.String,
  status: Schema.optionalKey(Schema.Number)
}) {}

// Invalidation tags: a Command that changes one refetches its queries.
export const NodesTag = Query.Tag("nodes")
export const AuditTag = Query.Tag("audit")
export const McpTokensTag = Query.Tag("mcp-tokens")
export const DashboardTag = Query.Tag("dashboard")
export const PlaneTag = Query.Tag("plane")

// A node's run identity is fully privileged.
export const runsAsRoot = (profile: Profile | undefined): boolean => {
  const user = (profile?.run_as ?? "").toLowerCase()
  return user === "root" || user === "system" || user.endsWith("\\system")
}

// Nodes "Update all" updates: online, behind the node release the plane
// hands out, and not the plane's own machine (whose node is part of the
// plane and updates with it).
export const updatableNodes = (nodes: ReadonlyArray<NodeStatus>, localId: string | undefined) =>
  nodes.filter((n) => n.online && n.update_available === true && n.id !== localId)
