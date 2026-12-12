import { Command, Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Effect, Layer, Schedule, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { ago, failureMessage, formatTime } from "../../components/view.ts"
import {
  ApiError,
  AuditTag,
  type NodeReleaseStatus,
  type PlaneInfo,
  PlaneTag,
  type PlaneUpdateStatus
} from "../../domain/Fleet.ts"
import { GetPlane } from "../../queries/GetPlane.ts"
import { GetPlaneUpdate } from "../../queries/GetPlaneUpdate.ts"
import { AppRoute } from "../../routes.ts"
import { FleetApi } from "../../services/FleetApi.ts"

export const PlanePageMessage = UiSchema.TaggedEnum({
  ClickedCheck: {},
  SucceededCheck: {},
  FailedCheck: { reason: Schema.String },
  ClickedUpdate: { startedAt: Schema.String },
  SucceededUpdatePlane: { message: Schema.String },
  FailedUpdatePlane: { reason: Schema.String }
})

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
            ? Effect.succeed(`Already on ${res.to ?? res.from}.`)
            : Effect.sleep("1 second").pipe(
              Effect.andThen(restarted(res.started_at ?? startedAt, res.to)),
              Effect.timeoutOrElse({
                duration: restartDeadline,
                orElse: () => Effect.fail(new ApiError({ message: `no answer within ${restartDeadline}` }))
              }),
              Effect.map((info) =>
                [
                  `The plane restarted on ${info.version} (was ${res.from}).`,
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
    notice: Schema.NullOr(Schema.String),
    error: Schema.NullOr(Schema.String)
  }),
  message: PlanePageMessage,
  queries: {
    plane: { query: GetPlane, args: () => ({}) },
    update: { query: GetPlaneUpdate, args: () => ({}) }
  }
})

const softwareCard = PlanePageDef.fragment((
  h,
  plane: PlaneInfo,
  result: AsyncResult.AsyncResult<PlaneUpdateStatus, unknown>
) => {
  const status = AsyncResult.isSuccess(result) ? result.value : undefined
  const updating = h.isRunning(UpdatePlane)
  const checking = h.isRunning(CheckPlaneUpdate)
  const checkButton = h.button.attr("type", "button").class("button", "small").disabled(checking || updating)
    .on("click", PlanePageMessage.ClickedCheck()).children(checking ? "Checking…" : "Check now")
  return h.section.class("card").children(
    h.h2("Plane software"),
    h.p.class("muted").children("Runs ", h.strong(plane.version), "."),
    updating
      ? h.div.class("progress").attr("role", "status").children(
        h.div.class("progress-step").children(
          h.span.class("spinner").attr("aria-hidden", "true"),
          "Updating and restarting the plane…"
        ),
        h.p.class("muted").children("This page reconnects by itself once the plane is back.")
      )
      : AsyncResult.isFailure(result)
      ? h.div.class("stack").children(
        h.p.class("error").children(failureMessage(result.cause)),
        h.div.class("actions").children(checkButton)
      )
      : status === undefined
      ? h.p.class("muted").children("Checking for a newer release…")
      : status.available && status.latest !== undefined
      ? h.div.class("stack").children(
        h.p(h.strong(status.latest), " is out."),
        status.can_update
          ? [
            h.p.class("muted").children(
              "Updating downloads it from GitHub, checks it against the release's signed manifest, replaces the ",
              "plane's binary and restarts the plane. Agents and nodes reconnect by themselves."
            ),
            h.div.class("actions").children(
              h.button.attr("type", "button").class("button", "primary")
                .on("click", PlanePageMessage.ClickedUpdate({ startedAt: plane.started_at ?? "" }))
                .children(`Update to ${status.latest}`),
              checkButton
            )
          ]
          : [
            h.p.class("notice").children(status.reason ?? "This plane cannot update itself from the dashboard."),
            h.div.class("actions").children(checkButton)
          ]
      )
      : h.div.class("stack").children(
        status.error !== undefined
          ? h.p.class("muted").children(`Could not check for a newer release: ${status.error}`)
          : h.p.class("muted").children(
            "Up to date",
            status.checked_at !== undefined ? ` (checked ${ago(status.checked_at)} ago).` : "."
          ),
        h.div.class("actions").children(checkButton)
      ),
    status?.node !== undefined && nodeReleaseView(h, status.node),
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
const nodeReleaseView = PlanePageDef.fragment((h, node: NodeReleaseStatus) => {
  const versions = [...new Set(Object.values(node.targets ?? {}))].sort()
  const how = node.policy === "binaries"
    ? "from the plane's --node-binaries"
    : node.policy === "own"
    ? "this plane's own release (--node-release own)"
    : node.policy === "latest"
    ? "the newest node release that works with this plane"
    : `pinned with --node-release ${node.policy}`
  return h.div.class("stack").children(
    h.p.class("muted").children(
      "Nodes are updated to ",
      versions.length === 0
        ? "the node binaries the plane has"
        : h.strong(versions.join(", ")),
      node.policy === "binaries" ? ` (${how}).` : `: ${how}. This machine's node updates with the plane.`
    ),
    node.error !== undefined && h.p.class("muted").children(`Could not look for newer node releases: ${node.error}`)
  )
})

const factsCard = PlanePageDef.fragment((h, plane: PlaneInfo) => {
  const row = (label: string, value: string | undefined, mono = false) =>
    value !== undefined && value !== "" &&
    h.div.key(label).children(h.dt(label), h.dd.class(mono && "mono").children(value))
  return h.section.class("card").children(
    h.h2("Details"),
    h.dl.class("facts").children(
      row("Version", plane.version),
      row("Tailnet address", plane.url),
      row("Binary", plane.executable, true),
      row("Running since", plane.started_at !== undefined ? formatTime(plane.started_at) : undefined),
      row("Plane ID", plane.id, true)
    )
  )
})

export const PlanePageNoDeps = PlanePageDef.make({
  init: () => ({ notice: null, error: null }),
  update: {
    ClickedCheck: ($) => $.evolve({ notice: null, error: null }).run(CheckPlaneUpdate.make({})),
    SucceededCheck: ($) => $.model,
    FailedCheck: ($, { reason }) => $.evolve({ error: reason }),
    ClickedUpdate: ($, { startedAt }) =>
      $.evolve({ notice: null, error: null }).run(UpdatePlane.make({ startedAt })),
    SucceededUpdatePlane: ($, { message }) => $.evolve({ notice: message }),
    FailedUpdatePlane: ($, { reason }) => $.evolve({ error: reason })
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
            softwareCard(h, plane, h.queries.update),
            factsCard(h, plane)
          )
      })
    )
})

export const PlanePage = PlanePageNoDeps.pipe(
  Component.provide(
    Layer.mergeAll(GetPlane.layer, GetPlaneUpdate.layer, CheckPlaneUpdate.layer, UpdatePlane.layer).pipe(
      Layer.provide(FleetApi.layerHttp)
    )
  )
)
