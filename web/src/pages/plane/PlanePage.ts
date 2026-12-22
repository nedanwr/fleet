import { Command, Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Effect, Layer, Schedule, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { ago, Badge, failureMessage, formatTime, isLocalDashboard } from "../../components/view.ts"
import {
  ApiError,
  AuditTag,
  DashboardDevice,
  DashboardTag,
  McpTokensTag,
  type NodeReleaseStatus,
  type PlaneInfo,
  PlaneTag,
  type PlaneUpdateStatus
} from "../../domain/Fleet.ts"
import { GetPlane, GetPlaneUpdate, ListDashboardDevices, ListMcpTokens } from "../../queries.ts"
import { AppRoute } from "../../routes.ts"
import { FleetApi } from "../../services/FleetApi.ts"

const DashboardChange = Schema.Union([
  Schema.Struct({ action: Schema.Literals(["Turn on", "Turn off"]), startedAt: Schema.String }),
  Schema.Struct({ action: Schema.Literals(["Allow", "Revoke"]), device: DashboardDevice })
])

export const PlanePageMessage = UiSchema.TaggedEnum({
  ChangeDashboard: { change: Schema.NullOr(DashboardChange) },
  ConfirmDashboard: { change: DashboardChange },
  SucceededDashboard: {},
  DashboardFeedback: { message: Schema.String, saved: Schema.Boolean },
  ClickedCheck: {},
  SucceededCheck: {},
  FailedCheck: { reason: Schema.String },
  ClickedUpdate: { startedAt: Schema.String },
  SucceededUpdatePlane: { message: Schema.String },
  FailedUpdatePlane: { reason: Schema.String },
  ClickedRevokeToken: { id: Schema.String },
  SucceededRevokeMcpToken: {},
  FailedRevokeMcpToken: { reason: Schema.String }
})

export class RevokeMcpToken extends Command.Service<RevokeMcpToken>()("plane/RevokeMcpToken", {
  args: { id: Schema.String },
  success: PlanePageMessage,
  invalidates: () => [McpTokensTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) =>
      api.revokeMcpToken(id).pipe(Effect.match({
        onSuccess: () => PlanePageMessage.SucceededRevokeMcpToken(),
        onFailure: (e) => PlanePageMessage.FailedRevokeMcpToken({ reason: e.message })
      }))
  }))
}

export class CheckPlaneUpdate extends Command.Service<CheckPlaneUpdate>()("plane/CheckPlaneUpdate", {
  args: {},
  success: PlanePageMessage,
  invalidates: () => [PlaneTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () =>
      api.planeUpdate(true).pipe(Effect.match({
        onSuccess: () => PlanePageMessage.SucceededCheck(),
        onFailure: (e) => PlanePageMessage.FailedCheck({ reason: e.message })
      }))
  }))
}

// How long the dashboard waits for the plane to come back after a restart.
const restartDeadline = "3 minutes"

const waitForRestart = (api: typeof FleetApi.Service, startedAt: string, to?: string) =>
  Effect.sleep("1 second").pipe(
    Effect.andThen(api.plane.pipe(
      Effect.flatMap((info) =>
        info.started_at !== undefined && info.started_at !== startedAt && (to === undefined || info.version === to)
          ? Effect.succeed(info)
          : Effect.fail(new ApiError({ message: "The plane has not restarted yet." }))
      ),
      Effect.retry({ schedule: Schedule.spaced("1 second") })
    )),
    Effect.timeoutOrElse({
      duration: restartDeadline,
      orElse: () => Effect.fail(new ApiError({ message: `no answer within ${restartDeadline}` }))
    })
  )

export class ChangeDashboard extends Command.Service<ChangeDashboard>()("plane/ChangeDashboard", {
  args: { change: DashboardChange },
  success: PlanePageMessage,
  invalidates: () => [PlaneTag, DashboardTag, AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ change }) => {
      const request = "device" in change
        ? api.setDashboardAccess(change.device, change.action === "Allow")
        : api.setHttps(change.action === "Turn on").pipe(
          Effect.flatMap(({ restarting }) => restarting ? waitForRestart(api, change.startedAt).pipe(Effect.asVoid) : Effect.void)
        )
      return request.pipe(Effect.match({
        onSuccess: () => PlanePageMessage.SucceededDashboard(),
        onFailure: (e) => PlanePageMessage.DashboardFeedback({
          message: e.message,
          saved: "startedAt" in change && e.status === 503
        })
      }))
    }
  }))
}

// Updates the plane, then waits for the new process to answer: it runs the
// new version, and its start time differs from the process that took the
// update.
export class UpdatePlane extends Command.Service<UpdatePlane>()("plane/UpdatePlane", {
  args: { startedAt: Schema.String },
  success: PlanePageMessage,
  invalidates: () => [PlaneTag, DashboardTag, AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ startedAt }) =>
      api.updatePlane.pipe(
        Effect.flatMap((res) =>
          !res.restarting
            ? Effect.succeed("The plane is already up to date.")
            : waitForRestart(api, res.started_at ?? startedAt, res.to).pipe(
              Effect.map(() =>
                [
                  `The plane restarted after updating from ${res.from}.`,
                  res.node !== undefined ? ` ${res.node} was updated to match.` : "",
                  res.warning !== undefined ? ` Note: ${res.warning}` : ""
                ].join("")
              ),
              Effect.mapError((e) =>
                new ApiError({
                  message: `The plane was updated to ${res.to ?? "the new build"} but has not come back yet (${e.message}). ` +
                    "Check 'fleet plane service status' on the plane machine."
                })
              )
            )
        ),
        Effect.match({
          onSuccess: (message) => PlanePageMessage.SucceededUpdatePlane({ message }),
          onFailure: (e) => PlanePageMessage.FailedUpdatePlane({ reason: e.message })
        })
      )
  }))
}

const PlanePageDef = Html.component({
  name: "PlanePage",
  model: Schema.Struct({
    confirmation: Schema.NullOr(DashboardChange),
    dashboardFeedback: Schema.NullOr(Schema.Struct({ message: Schema.String, saved: Schema.Boolean })),
    revokeError: Schema.NullOr(Schema.String),
    checkError: Schema.NullOr(Schema.String),
    notice: Schema.NullOr(Schema.String),
    error: Schema.NullOr(Schema.String)
  }),
  message: PlanePageMessage,
  queries: {
    plane: { query: GetPlane, args: () => ({}) },
    devices: { query: ListDashboardDevices, args: () => ({}) },
    tokens: { query: ListMcpTokens, args: () => ({}) },
    update: { query: GetPlaneUpdate, args: () => ({}) }
  }
})

const softwareCard = PlanePageDef.fragment((
  h,
  plane: PlaneInfo,
  result: AsyncResult.AsyncResult<PlaneUpdateStatus, unknown>,
  checkError: string | null
) => {
  const status = AsyncResult.isSuccess(result) ? result.value : undefined
  const updating = h.isRunning(UpdatePlane)
  const checking = h.isRunning(CheckPlaneUpdate) || AsyncResult.isInitial(result)
  const error = checkError ?? (AsyncResult.isFailure(result) ? failureMessage(result.cause) : status?.error)
  const latest = status?.available ? status.latest : undefined
  const ready = latest !== undefined && status?.can_update && !checking && !updating
  return h.section.children(
    h.h2("Plane software"),
    h.dl.class("facts").attr("aria-live", "polite").children(
      h.div(h.dt("Installed"), h.dd.class("mono").children(plane.version)),
      latest !== undefined && !checking && h.div(h.dt("Available"), h.dd.class("mono").children(latest)),
      updating || checking
        ? h.div(h.dt("Status"), h.dd.class("progress-step").children(
          h.span.class("spinner").attr("aria-hidden", "true"),
          updating ? "Updating and restarting…" : "Checking for updates…"
        ))
        : error
        ? h.div(h.dt("Status"), h.dd.class("error").children("Check failed: ", error))
        : latest === undefined && h.div(h.dt("Status"), h.dd(
          Badge(h, "good").children("Up to date"),
          status?.checked_at && h.span.class("muted", "small").children(` (checked ${ago(status.checked_at)} ago)`)
        ))
    ),
    latest !== undefined && !status?.can_update && !checking && !updating &&
      h.p.class("notice").children(status?.reason || "This plane cannot update itself from the dashboard."),
    updating
      ? h.p.class("muted").children("This page reconnects when the plane restarts.")
      : !checking && h.div.class("actions").children(
        ready && h.button.attr("type", "button").class("button", "primary")
          .disabled(h.isRunning(ChangeDashboard))
          .on("click", PlanePageMessage.ClickedUpdate({ startedAt: plane.started_at ?? "" }))
          .children("Update plane"),
        h.button.attr("type", "button").class("button").on("click", PlanePageMessage.ClickedCheck()).children("Check now")
      ),
    ready && h.p("Updating restarts the plane. Agents and nodes reconnect automatically."),
    h.details.class("hint", "small", "muted").children(
      h.summary("Update policy and terminal commands"),
      h.p("The plane verifies the GitHub download against the signed release manifest. ",
        "To update the plane from a terminal, run ", h.code("fleet plane update"), "."),
      status?.node && nodeReleaseView(h, status.node, plane.version),
      h.p(status?.node && status.node.policy !== "binaries" ? "Update other nodes" : "Update nodes",
        " from the ", h.a.attr("href", AppRoute.print(AppRoute.Machines())).children("machines list"),
        " or run ", h.code("fleet node update --all"), ".")
    ),
    status?.node?.error && h.p.class("error").children("Could not check node releases: ", status.node.error)
  )
})

// Node releases ship apart from the plane's: which one nodes are updated to.
const nodeReleaseView = PlanePageDef.fragment((h, node: NodeReleaseStatus, installed: string) => {
  const versions = [...new Set(Object.values(node.targets ?? {}))].sort()
  const releases = versions.map((v) => v === installed ? "the same release as the plane" : v)
  const policy = node.policy === "binaries" ? "--node-binaries"
    : node.policy === "own" ? "--node-release own"
    : node.policy === "latest" ? "--node-release latest"
    : "--node-release"
  return h.p(
    "Node updates use ",
    releases.length === 0 ? "local binaries" : new Intl.ListFormat("en", { type: "disjunction" }).format(releases),
    releases.length > 1 && ", depending on the platform",
    " (", h.code(policy), ").",
    node.policy !== "binaries" && " The plane machine’s node updates with the plane."
  )
})

const factsCard = PlanePageDef.fragment((h, plane: PlaneInfo) => {
  const row = (label: string, value: string | undefined) =>
    value !== undefined && value !== "" &&
    h.div.key(label).children(h.dt(label), h.dd.class("mono").children(value))
  return h.section.children(
    h.h2("Details"),
    h.dl.class("facts").children(
      row("Tailnet address", plane.url),
      row("Binary", plane.executable),
      row("Running since", plane.started_at !== undefined ? formatTime(plane.started_at) : undefined),
      row("Plane ID", plane.id)
    )
  )
})

const accessWarning =
  "An allowed device and everything that shares its network identity get full control of the fleet."

const dashboardAccess = PlanePageDef.fragment((
  h, plane: PlaneInfo, confirmation: typeof DashboardChange.Type | null,
  feedback: { message: string, saved: boolean } | null
) => {
  const { https, url } = plane
  const title = h.h2("Dashboard access")
  if (!https) return h.section(title, h.p.class("muted").children("Managing dashboard access requires a newer plane."))

  const local = isLocalDashboard()
  const saving = h.isRunning(ChangeDashboard)
  const busy = saving || h.isRunning(UpdatePlane)
  const toggle = https.enabled ? "Turn off" : "Turn on"
  return h.section.children(
    h.div.class("section-head").children(
      title,
      local && h.button.attr("type", "button").class("button").disabled(busy)
        .on("click", PlanePageMessage.ChangeDashboard({
          change: { action: toggle, startedAt: plane.started_at ?? "" }
        })).children(`${toggle} HTTPS`)
    ),
    h.div.class("actions").attr("aria-live", "polite").children(
      Badge(h, https.serving ? "good" : https.enabled ? "warn" : "neutral")
        .children(https.serving ? "HTTPS on" : https.enabled ? "HTTPS on, unavailable" : "HTTPS off"),
      url && (https.serving ? h.a.attr("href", url).children(url) : h.span.class("muted").children(url))
    ),
    https.enabled && !https.serving && https.error && h.p.class("error").children(https.error),
    !local && h.p.class("notice").children("Make changes from the plane’s own machine using localhost."),
    h.p.class("muted").children(accessWarning),
    feedback && h.p.class(feedback.saved ? "notice" : "error")
      .attr("role", feedback.saved ? "status" : "alert").children(feedback.message),
    saving
      ? h.p.class("progress-step").attr("role", "status").children(
        h.span.class("spinner").attr("aria-hidden", "true"), "Saving changes… This page reconnects if the plane restarts."
      )
      : AsyncResult.match(h.queries.devices, {
        onInitial: () => h.p.class("muted").children("Loading devices…"),
        onFailure: ({ cause }) => h.p.class("error").children(failureMessage(cause)),
        onSuccess: ({ value: devices }) => devices.length === 0
          ? h.p.class("muted").children(https.serving
            ? "Open the address above on another device to see it here."
            : "No devices have dashboard access.")
          : h.table.class("table", "tokens").children(
            h.thead(h.tr(h.th("Device"), h.th("Login"), h.th("Access"), local && h.th(""))),
            h.tbody(devices.map((device) => {
              const action = device.allowed_at ? "Revoke" : "Allow"
              const changedLogin = device.allowed_at && devices.some((other) =>
                !other.allowed_at && other.tailscale_id === device.tailscale_id && other.login !== device.login
              )
              return h.tr.key(`${action}:${device.tailscale_id}`).children(
                h.td(h.strong(device.name || device.tailscale_id)),
                h.td.attr("data-label", "Login").children(device.login),
                h.td.attr("data-label", "Access").children(
                  changedLogin ? "Login no longer matches"
                    : device.allowed_at ? ["Allowed ", h.time(formatTime(device.allowed_at))] : "Refused"
                ),
                local && h.td.class("right").children(
                  h.button.attr("type", "button").class("button", "small", device.allowed_at && "danger")
                    .disabled(busy).on("click", PlanePageMessage.ChangeDashboard({ change: { action, device } }))
                    .children(action)
                )
              )
            }))
          )
      }),
    confirmation && dashboardDialog(h, confirmation)
  )
})

const dashboardDialog = PlanePageDef.fragment((h, change: typeof DashboardChange.Type) => {
  const cancel = PlanePageMessage.ChangeDashboard({ change: null })
  const title = "device" in change
    ? `${change.action} dashboard access for ${change.device.name || change.device.tailscale_id}?`
    : `${change.action} HTTPS?`
  return h.dialog.class("dialog").attr("aria-label", title).modal(true)
    .on("cancel", cancel).on("close", cancel).children(
      h.h2(title),
      "device" in change && h.p.class("muted").children(change.device.login, " ", h.code(change.device.tailscale_id)),
      h.p(change.action === "Allow" ? accessWarning
        : change.action === "Revoke" ? "This removes dashboard access for the login shown above. " +
          "Agent tokens and machines added from this device remain — check Agent access on this page and Machines."
        : change.action === "Turn off"
        ? "The plane will restart. Other devices will lose dashboard access, and remote agents using the HTTPS address will stop connecting. " +
          "Machines that saved that address may go offline until you update them or add them again."
        : "The plane will restart to make the dashboard available to allowed devices on your private network."),
      h.div.class("actions").children(
        h.button.attr("type", "button").class("button").on("click", cancel).children("Cancel"),
        h.button.attr("type", "button").class("button", change.action === "Revoke" || change.action === "Turn off" ? "danger" : "primary")
          .on("click", PlanePageMessage.ConfirmDashboard({ change })).children(change.action)
      )
    )
})

export const PlanePageNoDeps = PlanePageDef.make({
  init: () => ({ confirmation: null, dashboardFeedback: null, notice: null, error: null, checkError: null, revokeError: null }),
  update: {
    ChangeDashboard: ($, { change }) => $.evolve({ confirmation: change }),
    ConfirmDashboard: ($, { change }) =>
      $.evolve({ confirmation: null, dashboardFeedback: null }).run(ChangeDashboard.make({ change })),
    SucceededDashboard: ($) => $.model,
    DashboardFeedback: ($, { message, saved }) => $.evolve({ dashboardFeedback: { message, saved } }),
    ClickedCheck: ($) => $.evolve({ notice: null, error: null, checkError: null }).run(CheckPlaneUpdate.make({})),
    SucceededCheck: ($) => $.model,
    FailedCheck: ($, { reason }) => $.evolve({ checkError: reason }),
    ClickedUpdate: ($, { startedAt }) =>
      $.evolve({ notice: null, error: null, checkError: null }).run(UpdatePlane.make({ startedAt })),
    SucceededUpdatePlane: ($, { message }) => $.evolve({ notice: message }),
    FailedUpdatePlane: ($, { reason }) => $.evolve({ error: reason }),
    ClickedRevokeToken: ($, { id }) => $.evolve({ revokeError: null }).run(RevokeMcpToken.make({ id })),
    SucceededRevokeMcpToken: ($) => $.model,
    FailedRevokeMcpToken: ($, { reason }) => $.evolve({ revokeError: reason })
  },
  head: () => [Head.title("Plane")],
  view: (h, model) =>
    h.div.class("page").children(
      h.header.class("page-head").children(h.h1("Plane")),
      model.notice !== null && h.p.class("banner", "good").attr("role", "status").children(model.notice),
      model.error !== null && h.p.class("banner", "danger").attr("role", "alert").children(model.error),
      AsyncResult.match(h.queries.plane, {
        onInitial: () => h.p.class("muted").children("Loading…"),
        onFailure: ({ cause }) =>
          h.isRunning(UpdatePlane) || h.isRunning(ChangeDashboard)
            ? h.p.class("muted").children("The plane is restarting…")
            : h.p.class("error").attr("role", "alert").children(failureMessage(cause)),
        onSuccess: ({ value: plane }) =>
          h.div.class("grid").children(
            softwareCard(h, plane, h.queries.update, model.checkError),
            factsCard(h, plane)
          )
      }),
      AsyncResult.isSuccess(h.queries.plane) &&
        dashboardAccess(h, h.queries.plane.value, model.confirmation, model.dashboardFeedback),
      h.section.children(
        h.div.class("section-head").children(
          h.h2("Agent access"),
          h.a.attr("href", AppRoute.print(AppRoute.Connect())).children("Connect an agent")
        ),
        model.revokeError !== null && h.p.class("error").attr("role", "alert").children(model.revokeError),
        AsyncResult.match(h.queries.tokens, {
          onInitial: () => h.p.class("muted").children("Loading tokens…"),
          onFailure: ({ cause }) => h.p.class("error").children(failureMessage(cause)),
          onSuccess: ({ value: tokens }) =>
            tokens.length === 0
              ? h.p.class("muted").children("No remote agents have access tokens.")
              : h.table.class("table", "tokens").children(
                h.thead(h.tr(h.th("Token"), h.th("Created"), h.th("Last used"), h.th(""))),
                h.tbody(tokens.map((t) =>
                  h.tr.key(t.id).children(
                    h.td(h.strong(t.name), " ", h.code.class("muted").children(t.id)),
                    h.td.attr("data-label", "Created").children(h.time(formatTime(t.created))),
                    h.td.attr("data-label", "Last used").children(t.last_used !== undefined ? h.time(`${ago(t.last_used)} ago`) : "never"),
                    h.td.class("right").children(
                      h.button.attr("type", "button").class("button", "small", "danger")
                        .disabled(h.isRunning(RevokeMcpToken))
                        .on("click", PlanePageMessage.ClickedRevokeToken({ id: t.id })).children("Revoke")
                    )
                  )
                ))
              )
        })
      )
    )
})

export const PlanePage = PlanePageNoDeps.pipe(
  Component.provide(
    Layer.mergeAll(
      GetPlane.layer, GetPlaneUpdate.layer, CheckPlaneUpdate.layer, UpdatePlane.layer,
      ListDashboardDevices.layer, ChangeDashboard.layer, ListMcpTokens.layer, RevokeMcpToken.layer
    ).pipe(Layer.provide(FleetApi.layerHttp))
  )
)
