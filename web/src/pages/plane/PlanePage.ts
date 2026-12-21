import { Command, Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Effect, Layer, Schedule, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { ago, Badge, failureMessage, formatTime } from "../../components/view.ts"
import {
  ApiError,
  AuditTag,
  McpTokensTag,
  type NodeReleaseStatus,
  type PlaneInfo,
  PlaneTag,
  type PlaneUpdateStatus
} from "../../domain/Fleet.ts"
import { GetPlane, GetPlaneUpdate, ListMcpTokens } from "../../queries.ts"
import { AppRoute } from "../../routes.ts"
import { FleetApi } from "../../services/FleetApi.ts"

export const PlanePageMessage = UiSchema.TaggedEnum({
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

// How long the dashboard waits for the plane to come back after an update.
const restartDeadline = "3 minutes"

// Updates the plane, then waits for the new process to answer: it runs the
// new version, and its start time differs from the process that took the
// update.
export class UpdatePlane extends Command.Service<UpdatePlane>()("plane/UpdatePlane", {
  args: { startedAt: Schema.String },
  success: PlanePageMessage,
  invalidates: () => [PlaneTag, AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    const restarted = (startedAt: string, to: string | undefined) =>
      api.plane.pipe(
        Effect.flatMap((info) =>
          info.started_at !== undefined && info.started_at !== startedAt && (to === undefined || info.version === to)
            ? Effect.succeed(info)
            : Effect.fail(new ApiError({ message: "The plane has not restarted yet." }))
        ),
        Effect.retry({ schedule: Schedule.spaced("1 second") })
      )
    return ({ startedAt }) =>
      api.updatePlane.pipe(
        Effect.flatMap((res) =>
          !res.restarting
            ? Effect.succeed("The plane is already up to date.")
            : Effect.sleep("1 second").pipe(
              Effect.andThen(restarted(res.started_at ?? startedAt, res.to)),
              Effect.timeoutOrElse({
                duration: restartDeadline,
                orElse: () => Effect.fail(new ApiError({ message: `no answer within ${restartDeadline}` }))
              }),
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
                    "Check 'fleet plane service status' on this machine."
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
    revokeError: Schema.NullOr(Schema.String),
    checkError: Schema.NullOr(Schema.String),
    notice: Schema.NullOr(Schema.String),
    error: Schema.NullOr(Schema.String)
  }),
  message: PlanePageMessage,
  queries: {
    plane: { query: GetPlane, args: () => ({}) },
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
          .on("click", PlanePageMessage.ClickedUpdate({ startedAt: plane.started_at ?? "" }))
          .children("Update plane"),
        h.button.attr("type", "button").class("button").on("click", PlanePageMessage.ClickedCheck()).children("Check now")
      ),
    ready && h.p.class("muted").children(
      "The plane verifies the GitHub download against the signed release manifest, then restarts. Agents and nodes reconnect automatically."
    ),
    status?.node !== undefined && nodeReleaseView(h, status.node, plane.version),
    h.p.class("muted", "small").children(
      "From a terminal: ",
      h.code("fleet plane update"),
      ". Nodes update separately, from the ",
      h.a.attr("href", AppRoute.print(AppRoute.Machines())).children("machines list"),
      " or with ",
      h.code("fleet node update --all"),
      "."
    )
  )
})

// Node releases ship apart from the plane's: which one nodes are updated to.
const nodeReleaseView = PlanePageDef.fragment((h, node: NodeReleaseStatus, installed: string) => {
  const versions = [...new Set(Object.values(node.targets ?? {}))].sort()
  const releases = versions.map((v) => v === installed ? "the same release as the plane" : v)
  const policy = node.policy === "binaries" ? "--node-binaries"
    : node.policy === "own" ? "--node-release own"
    : node.policy === "latest" ? "--node-release latest"
    : "pinned with --node-release"
  return h.div.class("stack").children(
    h.p.class("muted").children(
      "Node updates use ",
      releases.length === 0 ? "local binaries" : new Intl.ListFormat("en", { type: "disjunction" }).format(releases),
      releases.length > 1 && ", depending on the platform",
      ` (${policy}).`,
      node.policy !== "binaries" && " This machine's node updates with the plane."
    ),
    node.error !== undefined && h.p.class("muted").children(`Could not look for newer node releases: ${node.error}`)
  )
})

const factsCard = PlanePageDef.fragment((h, plane: PlaneInfo) => {
  const row = (label: string, value: string | undefined, mono = false) =>
    value !== undefined && value !== "" &&
    h.div.key(label).children(h.dt(label), h.dd.class(mono && "mono").children(value))
  return h.section.children(
    h.h2("Details"),
    h.dl.class("facts").children(
      row("Tailnet address", plane.url),
      row("Binary", plane.executable, true),
      row("Running since", plane.started_at !== undefined ? formatTime(plane.started_at) : undefined),
      row("Plane ID", plane.id, true)
    )
  )
})

export const PlanePageNoDeps = PlanePageDef.make({
  init: () => ({ notice: null, error: null, checkError: null, revokeError: null }),
  update: {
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
          h.isRunning(UpdatePlane)
            ? h.p.class("muted").children("The plane is restarting…")
            : h.p.class("error").attr("role", "alert").children(failureMessage(cause)),
        onSuccess: ({ value: plane }) =>
          h.div.class("grid").children(
            softwareCard(h, plane, h.queries.update, model.checkError),
            factsCard(h, plane)
          )
      }),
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
                    h.td.attr("data-label", "Created").children(formatTime(t.created)),
                    h.td.attr("data-label", "Last used").children(t.last_used !== undefined ? `${ago(t.last_used)} ago` : "never"),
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
      ListMcpTokens.layer, RevokeMcpToken.layer
    ).pipe(Layer.provide(FleetApi.layerHttp))
  )
)
