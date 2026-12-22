import { Context, Effect, Layer, Schema } from "effect"
import { HttpClient, HttpClientRequest, type HttpClientResponse } from "effect/http"
import {
  ApiError,
  AuditEntry,
  AutoScan,
  KeptScan,
  DashboardDevice,
  Device,
  ElevationResult,
  InstallJob,
  type InstallRequest,
  JoinToken,
  McpToken,
  McpTokenCreated,
  DiskHistory,
  NodeMetrics,
  NodeDisks,
  NodeStatus,
  StorageResult,
  PlaneInfo,
  PlaneUpdateResult,
  PlaneUpdateStatus,
  UpdateResult
} from "../domain/Fleet.ts"

// All the dashboard's I/O goes through the plane's admin API, which the
// plane serves to the dashboard on localhost. Requests that change anything
// carry X-Fleet-UI, which the plane requires so other sites can't forge them.
export class FleetApi extends Context.Service<FleetApi, {
  readonly plane: Effect.Effect<PlaneInfo, ApiError>
  setHttps(enabled: boolean): Effect.Effect<{ readonly restarting: boolean }, ApiError>
  dashboardDevices(list: "pending" | "devices"): Effect.Effect<ReadonlyArray<DashboardDevice>, ApiError>
  setDashboardAccess(device: DashboardDevice, allow: boolean): Effect.Effect<void, ApiError>
  planeUpdate(refresh: boolean): Effect.Effect<PlaneUpdateStatus, ApiError>
  readonly updatePlane: Effect.Effect<PlaneUpdateResult, ApiError>
  readonly nodes: Effect.Effect<ReadonlyArray<NodeStatus>, ApiError>
  readonly storage: Effect.Effect<ReadonlyArray<typeof NodeDisks.Type>, ApiError>
  metrics(id: string, window: string): Effect.Effect<typeof NodeMetrics.Type, ApiError>
  diskHistory(id: string): Effect.Effect<typeof DiskHistory.Type, ApiError>
  setAutoScan(settings: Partial<typeof AutoScan.Type>): Effect.Effect<typeof AutoScan.Type, ApiError>
  keptScans(id: string): Effect.Effect<ReadonlyArray<typeof KeptScan.Type>, ApiError>
  scan(id: string, path: string, elevate: boolean): Effect.Effect<typeof StorageResult.Type, ApiError>
  audit(node: string, limit: number): Effect.Effect<ReadonlyArray<AuditEntry>, ApiError>
  readonly devices: Effect.Effect<ReadonlyArray<Device>, ApiError>
  install(id: string): Effect.Effect<InstallJob, ApiError>
  readonly mcpTokens: Effect.Effect<ReadonlyArray<McpToken>, ApiError>
  setNote(id: string, note: string): Effect.Effect<void, ApiError>
  setTags(id: string, tags: ReadonlyArray<string>): Effect.Effect<void, ApiError>
  setElevation(id: string, elevation: string): Effect.Effect<ElevationResult, ApiError>
  updateNode(id: string): Effect.Effect<UpdateResult, ApiError>
  revoke(id: string): Effect.Effect<void, ApiError>
  readonly issueToken: Effect.Effect<JoinToken, ApiError>
  startInstall(req: InstallRequest): Effect.Effect<InstallJob, ApiError>
  createMcpToken(name: string): Effect.Effect<McpTokenCreated, ApiError>
  revokeMcpToken(id: string): Effect.Effect<void, ApiError>
}>()("fleet/FleetApi") {
  static readonly layerHttp = Layer.effect(
    FleetApi,
    Effect.gen(function*() {
      const client = yield* HttpClient.HttpClient

      // Runs a request and turns any failure, including the plane's own
      // {"error": "..."} answers, into an ApiError with a readable message.
      const send = (request: HttpClientRequest.HttpClientRequest) =>
        client.execute(request.pipe(HttpClientRequest.setHeader("X-Fleet-UI", "1"))).pipe(
          Effect.mapError((cause) => new ApiError({ message: `The plane is not reachable (${cause.message}).` })),
          Effect.flatMap((res) =>
            res.status < 300
              ? Effect.succeed(res)
              : res.json.pipe(
                Effect.orElseSucceed(() => ({})),
                Effect.flatMap((body) => Effect.fail(new ApiError({ status: res.status, message: errorOf(body, res.status) })))
              )
          )
        )

      const decode = <S extends Schema.Constraint>(schema: S) => (res: HttpClientResponse.HttpClientResponse) =>
        res.json.pipe(
          Effect.flatMap(Schema.decodeUnknownEffect(schema)),
          Effect.mapError(() => new ApiError({ message: "The plane sent an answer the dashboard can't read." }))
        )

      const getJson = <S extends Schema.Constraint>(url: string, schema: S) =>
        send(HttpClientRequest.get(url)).pipe(Effect.flatMap(decode(schema)))

      const withBody = (
        method: "put" | "post",
        url: string,
        body: unknown
      ) => HttpClientRequest[method](url).pipe(HttpClientRequest.bodyJsonUnsafe(body))

      const node = (id: string) => `/admin/nodes/${encodeURIComponent(id)}`

      return FleetApi.of({
        plane: getJson("/admin/plane", PlaneInfo),
        setHttps: (enabled) => send(withBody("put", "/admin/plane/https", { enabled })).pipe(
          Effect.flatMap(decode(Schema.Struct({ restarting: Schema.Boolean })))
        ),
        dashboardDevices: (list) =>
          getJson(`/admin/dashboard/${list}`, Schema.NullOr(Schema.Array(DashboardDevice))).pipe(
            Effect.map((devices) => devices ?? [])
          ),
        setDashboardAccess: (device, allow) => {
          const url = `/admin/dashboard/devices/${encodeURIComponent(device.tailscale_id)}`
          return send(allow ? withBody("post", url, { login: device.login }) : HttpClientRequest.delete(url)).pipe(Effect.asVoid)
        },
        planeUpdate: (refresh) => getJson(`/admin/plane/update${refresh ? "?refresh=1" : ""}`, PlaneUpdateStatus),
        updatePlane: send(withBody("post", "/admin/plane/update", {})).pipe(Effect.flatMap(decode(PlaneUpdateResult))),
        nodes: getJson("/admin/nodes", Schema.NullOr(Schema.Array(NodeStatus))).pipe(
          Effect.map((nodes) => nodes ?? [])
        ),
        storage: getJson("/admin/storage", Schema.Array(NodeDisks)),
        metrics: (id, window) => getJson(`${node(id)}/metrics?window=${window}&points=${window === "1m" ? 1 : 60}`, NodeMetrics),
        diskHistory: (id) => getJson(`${node(id)}/metrics?window=7d&points=56`, DiskHistory),
        setAutoScan: (settings) => send(withBody("put", "/admin/storage/auto", settings)).pipe(Effect.flatMap(decode(AutoScan))),
        keptScans: (id) => getJson(`${node(id)}/storage`, Schema.Array(KeptScan)),
        scan: (id, path, elevate) =>
          send(withBody("post", `${node(id)}/storage`, { path, elevate })).pipe(Effect.flatMap(decode(StorageResult))),
        audit: (nodeId, limit) =>
          getJson(
            `/admin/audit?limit=${limit}${nodeId === "" ? "" : `&node=${encodeURIComponent(nodeId)}`}`,
            Schema.Array(AuditEntry)
          ),
        devices: getJson("/admin/devices", Schema.Array(Device)),
        install: (id) => getJson(`/admin/installs/${encodeURIComponent(id)}`, InstallJob),
        mcpTokens: getJson("/admin/mcp-tokens", Schema.Array(McpToken)),
        setNote: (id, note) => send(withBody("put", `${node(id)}/note`, { note })).pipe(Effect.asVoid),
        setTags: (id, tags) => send(withBody("put", `${node(id)}/tags`, { tags })).pipe(Effect.asVoid),
        setElevation: (id, elevation) =>
          send(withBody("put", `${node(id)}/elevation`, { elevation })).pipe(Effect.flatMap(decode(ElevationResult))),
        updateNode: (id) => send(withBody("post", `${node(id)}/update`, {})).pipe(Effect.flatMap(decode(UpdateResult))),
        revoke: (id) => send(HttpClientRequest.delete(node(id))).pipe(Effect.asVoid),
        issueToken: send(withBody("post", "/admin/tokens", {})).pipe(Effect.flatMap(decode(JoinToken))),
        startInstall: (req) => send(withBody("post", "/admin/installs", req)).pipe(Effect.flatMap(decode(InstallJob))),
        createMcpToken: (name) =>
          send(withBody("post", "/admin/mcp-tokens", { name })).pipe(Effect.flatMap(decode(McpTokenCreated))),
        revokeMcpToken: (id) =>
          send(HttpClientRequest.delete(`/admin/mcp-tokens/${encodeURIComponent(id)}`)).pipe(Effect.asVoid)
      })
    })
  )
}

const errorOf = (body: unknown, status: number): string => {
  if (typeof body === "object" && body !== null && "error" in body && typeof body.error === "string") {
    return body.error
  }
  return `The plane answered ${status}.`
}
