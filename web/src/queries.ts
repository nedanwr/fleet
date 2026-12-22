import { Query } from "@effect/ui"
import { AsyncResult } from "effect/reactivity"
import { Effect, Schema } from "effect"
import {
  ApiError,
  AuditEntry,
  AuditTag,
  DashboardDevice,
  DashboardTag,
  Device,
  InstallJob,
  KeptScan,
  McpToken,
  McpTokensTag,
  DiskHistory,
  MetricWindow,
  NodeMetrics,
  NodeDisks,
  NodeStatus,
  NodesTag,
  PlaneInfo,
  PlaneTag,
  PlaneUpdateStatus
} from "./domain/Fleet.ts"
import { FleetApi } from "./services/FleetApi.ts"

export class GetPlane extends Query.Service<GetPlane>()("fleet/GetPlane", {
  success: PlaneInfo,
  error: ApiError,
  staleTime: "1 minute",
  tags: [PlaneTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.plane
  }))
}

// Whether a newer plane release is out. The plane asks GitHub at most every
// few hours; the Plane page's "Check now" makes it ask again.
export class GetPlaneUpdate extends Query.Service<GetPlaneUpdate>()("fleet/GetPlaneUpdate", {
  success: PlaneUpdateStatus,
  error: ApiError,
  staleTime: "10 minutes",
  tags: [PlaneTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.planeUpdate(false)
  }))
}

const pollTimeout = Effect.timeoutOrElse({
  duration: "10 seconds",
  orElse: () => Effect.fail(new ApiError({ message: "Plane not answering." }))
})

// Polled, so machines going on- and offline show without a reload.
export class ListNodes extends Query.Service<ListNodes>()("fleet/ListNodes", {
  success: Schema.Array(NodeStatus),
  error: ApiError,
  staleTime: "2 seconds",
  refetchInterval: "3 seconds",
  tags: [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.nodes.pipe(pollTimeout)
  }))
}

export class ListStorage extends Query.Service<ListStorage>()("fleet/ListStorage", {
  success: Schema.Array(NodeDisks),
  error: ApiError,
  staleTime: "2 seconds",
  refetchInterval: "3 seconds",
  tags: [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.storage.pipe(pollTimeout)
  }))
}

export class GetMetrics extends Query.Service<GetMetrics>()("fleet/GetMetrics", {
  args: { id: Schema.String, window: Schema.Literals(["1m", ...MetricWindow.literals]) },
  success: NodeMetrics,
  error: ApiError,
  staleTime: "30 seconds",
  refetchInterval: "30 seconds"
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id, window }) => api.metrics(id, window).pipe(pollTimeout)
  }))
}

export class GetKeptScans extends Query.Service<GetKeptScans>()("fleet/GetKeptScans", {
  args: { id: Schema.String },
  success: Schema.Array(KeptScan),
  error: ApiError,
  staleTime: "1 minute",
  refetchInterval: "1 minute"
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) => api.keptScans(id).pipe(pollTimeout)
  }))
}

export class GetDiskHistory extends Query.Service<GetDiskHistory>()("fleet/GetDiskHistory", {
  args: { id: Schema.String },
  success: DiskHistory,
  error: ApiError,
  staleTime: "5 minutes",
  refetchInterval: "5 minutes"
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) => api.diskHistory(id).pipe(pollTimeout)
  }))
}

export class ListDevices extends Query.Service<ListDevices>()("fleet/ListDevices", {
  success: Schema.Array(Device),
  error: ApiError,
  staleTime: "10 seconds",
  tags: [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.devices
  }))
}

// A push install's progress, polled every second until it finishes.
export class GetInstall extends Query.Service<GetInstall>()("fleet/GetInstall", {
  args: { id: Schema.String },
  success: InstallJob,
  error: ApiError,
  staleTime: 0,
  refetchInterval: (result) =>
    AsyncResult.isSuccess(result) && result.value.state !== "running" ? undefined : "1 second"
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) => api.install(id)
  }))
}

// The newest entries first; node "" means every node.
export class ListAudit extends Query.Service<ListAudit>()("fleet/ListAudit", {
  args: { node: Schema.String, limit: Schema.Number },
  success: Schema.Array(AuditEntry),
  error: ApiError,
  staleTime: "2 seconds",
  refetchInterval: "5 seconds",
  tags: [AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ limit, node }) => api.audit(node, limit).pipe(pollTimeout)
  }))
}

export class ListDashboardDevices extends Query.Service<ListDashboardDevices>()("fleet/ListDashboardDevices", {
  success: Schema.Array(DashboardDevice),
  error: ApiError,
  staleTime: "3 seconds",
  refetchInterval: (result) => AsyncResult.isSuccess(result) ? "5 seconds" : undefined,
  tags: [DashboardTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => Effect.all([api.dashboardDevices("pending"), api.dashboardDevices("devices")], {
      concurrency: "unbounded"
    }).pipe(Effect.map(([pending, allowed]) => [...pending, ...allowed]))
  }))
}

export class ListMcpTokens extends Query.Service<ListMcpTokens>()("fleet/ListMcpTokens", {
  success: Schema.Array(McpToken),
  error: ApiError,
  staleTime: "10 seconds",
  tags: [McpTokensTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.mcpTokens
  }))
}
