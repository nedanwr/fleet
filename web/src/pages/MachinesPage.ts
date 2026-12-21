import { Command, Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Effect, Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { Badge, elevationLabel, failureMessage, Icon, latest, staleData, StaleNotice, MachineTile, PlaneHostTag, platformOf, StatusDot, statusText } from "../components/view.ts"
import { AuditTag, type NodeStatus, NodesTag, runsAsRoot, updatableNodes } from "../domain/Fleet.ts"
import { GetPlane, ListNodes } from "../queries.ts"
import { FleetApi } from "../services/FleetApi.ts"
import { AppRoute, machineUrl } from "../routes.ts"

const Filter = Schema.Literals(["All", "Online", "Offline"])

export const MachinesPageMessage = UiSchema.TaggedEnum({
  Filtered: { filter: Filter },
  ClickedUpdateAll: { nodes: Schema.Array(Schema.Struct({ id: Schema.String, hostname: Schema.String })) },
  FinishedUpdateAll: { notice: Schema.NullOr(Schema.String), error: Schema.NullOr(Schema.String) }
})

// Updates the given nodes, a few at a time, and sums up how it went.
export class UpdateAllNodes extends Command.Service<UpdateAllNodes>()("machines/UpdateAllNodes", {
  args: { nodes: Schema.Array(Schema.Struct({ id: Schema.String, hostname: Schema.String })) },
  success: MachinesPageMessage,
  invalidates: () => [NodesTag, AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ nodes }) =>
      Effect.forEach(nodes, ({ hostname, id }) =>
        api.updateNode(id).pipe(Effect.match({
          onSuccess: (res) => ({ hostname, ok: true as const, restarting: res.restarting, from: res.from, to: res.to }),
          onFailure: (e) => ({ hostname, ok: false as const, reason: e.message })
        })), { concurrency: 4 }).pipe(Effect.map((results) => {
          const updating = results.filter((r) => r.ok && r.restarting).length
          // A node left as it is on a release other than the one it was
          // offered (say, newer than a fallback the plane hands out) was
          // not updated; say so rather than call it up to date.
          const skipped = results.flatMap((r) =>
            r.ok && !r.restarting && r.to !== undefined && r.to !== r.from
              ? [`${r.hostname} runs ${r.from}, newer than ${r.to}`]
              : []
          )
          const failed = results.flatMap((r) => r.ok ? [] : [`${r.hostname}: ${r.reason}`])
          const notices = [
            updating === 1
              ? "Updated 1 machine; it is back online."
              : updating > 1
              ? `Updated ${updating} machines; they are back online.`
              : skipped.length === 0 && failed.length === 0
              ? "Every machine is already up to date."
              : null,
            skipped.length > 0 ? `Left as they are: ${skipped.join("; ")}.` : null
          ].filter((n) => n !== null)
          return MachinesPageMessage.FinishedUpdateAll({
            notice: notices.length > 0 ? notices.join(" ") : null,
            error: failed.length > 0 ? `Not updated: ${failed.join("; ")}` : null
          })
        }))
  }))
}

export const MachinesPageNoDeps = Html.component({
  name: "MachinesPage",
  model: Schema.Struct({
    filter: Filter,
    notice: Schema.NullOr(Schema.String),
    error: Schema.NullOr(Schema.String)
  }),
  message: MachinesPageMessage,
  queries: {
    nodes: { query: ListNodes, args: () => ({}) },
    plane: { query: GetPlane, args: () => ({}) }
  }
}).make({
  init: () => ({ filter: "All", notice: null, error: null }),
  update: {
    Filtered: ($, { filter }) => $.evolve({ filter }),
    ClickedUpdateAll: ($, { nodes }) => $.evolve({ notice: null, error: null }).run(UpdateAllNodes.make({ nodes })),
    FinishedUpdateAll: ($, { error, notice }) => $.evolve({ notice, error })
  },
  head: () => [Head.title("Machines")],
  view: (h, model) => {
    const localId = AsyncResult.isSuccess(h.queries.plane) ? h.queries.plane.value.local_node_id : undefined
    const row = (node: NodeStatus) => {
      const p = node.profile
      return h.tr.key(node.id).children(
        h.td(
          h.div.class("host-line").children(
            MachineTile(h, nodes.indexOf(node)),
            h.a.attr("href", machineUrl(node.id)).class("machine").children(node.hostname),
            h.span.class("status").children(
              StatusDot(h, node.online, stale), statusText(node, stale),
              node.update_available === true &&
                Badge(h, "warn").children(
                  node.update_target !== undefined ? `update to ${node.update_target}` : "update available"
                ),
              node.update_available !== true && node.newer_than_plane === true &&
                Badge(h, "neutral").children("newer than plane")
            )
          )
        ),
        h.td(
          h.div.class("platform").children(
            h.span(platformOf(node)),
            p?.arch !== undefined && p.os_version !== undefined && h.span.class("arch").children(p.arch)
          )
        ),
        h.td.attr("data-label", "Agent account").children(
          runsAsRoot(p)
            ? Badge(h, "danger").children(p?.run_as ?? "root")
            : (p?.run_as ?? "")
        ),
        h.td.attr("data-label", "Elevation").children(
          p?.elevation === undefined || p.elevation === ""
            ? h.span.class("muted").children("No supervisor")
            : Badge(h, p.elevation === "always" ? "warn" : "neutral").children(elevationLabel(p.elevation))
        ),
        h.td(
          (node.tags?.includes("plane") || node.id === localId) && PlaneHostTag(h),
          (node.tags ?? []).filter((t) => t !== "plane").map((t) => h.span.key(t).class("tag").children(t))
        )
      )
    }
    const stale = staleData(h.queries.nodes) !== undefined
    const result = latest(h.queries.nodes)
    const nodes = AsyncResult.isSuccess(result) ? result.value : []
    const online = nodes.filter((n) => n.online).length
    const updatable = updatableNodes(nodes, localId)
    const updatingAll = h.isRunning(UpdateAllNodes)
    const addMachine = h.a.attr("href", AppRoute.print(AppRoute.Add())).class("button", "primary", "add-machine")
      .children(Icon(h, "M5 12h14M12 5v14"), "Add machine")
    const visible = nodes.filter((n) => model.filter === "All" || n.online === (model.filter === "Online"))
    return h.div.class("page").children(
      h.header.class("page-head").children(h.h1("Machines")),
      StaleNotice(h, h.queries.nodes),
      nodes.length > 0 && h.div.class("toolbar").children(
        h.div.class("filters").children(
          Filter.literals.map((filter) => h.button.key(filter).class("tab")
            .attr("aria-pressed", model.filter === filter ? "true" : "false")
            .on("click", MachinesPageMessage.Filtered({ filter })).children(
              filter, (!stale || filter === "All") && h.span.class("mono").children(String(filter === "All" ? nodes.length : filter === "Online" ? online : nodes.length - online))
            ))
        ),
        h.div.class("actions").children(
          (updatable.length > 0 || updatingAll) &&
          h.button.attr("type", "button").class("button").disabled(updatingAll)
            .attr("title", "Send this plane's node binary to every online machine that runs an older version")
            .on(
              "click",
              MachinesPageMessage.ClickedUpdateAll({
                nodes: updatable.map(({ hostname, id }) => ({ id, hostname }))
              })
            )
            .children(updatingAll ? "Updating…" : `Update all (${updatable.length})`),
          addMachine
        )
      ),
      model.notice !== null && h.p.class("banner", "good").attr("role", "status").children(model.notice),
      model.error !== null && h.p.class("banner", "danger").attr("role", "alert").children(model.error),
      AsyncResult.match(result, {
        onInitial: () => h.p.class("muted").children("Loading machines…"),
        onFailure: ({ cause }) => h.p.class("error").attr("role", "alert").children(failureMessage(cause)),
        onSuccess: ({ value: nodes }) =>
          nodes.length === 0
            ? h.div.class("empty").children(
              h.h2("No machines yet"),
              h.p("Add a machine with a one-line install command, or let the plane install it over SSH."),
              addMachine
            )
            : visible.length === 0 ? h.p.class("muted").children(`No ${model.filter.toLowerCase()} machines.`)
            : h.table.class("table", "roster").children(
                h.thead(h.tr(
                  h.th("Machine"),
                  h.th("Platform"),
                  h.th("Agent account"),
                  h.th("Elevation"),
                  h.th("Tags")
                )),
                h.tbody(visible.map(row))
              )
      })
    )
  }
})

export const MachinesPage = MachinesPageNoDeps.pipe(
  Component.provide(
    Layer.mergeAll(ListNodes.layer, GetPlane.layer, UpdateAllNodes.layer).pipe(Layer.provide(FleetApi.layerHttp))
  )
)
