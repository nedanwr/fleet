import { Command, Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Effect, Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { osLogos } from "../components/osLogos.ts"
import { Badge, bytes, downloadIcon, failureMessage, Icon, latest, staleData, StaleNotice, MachineTile, PlaneHostTag, machineColor, sampleAge, StatusDot, statusText } from "../components/view.ts"
import { AuditTag, NodeStatus, NodesTag, runsAsRoot, updatableNodes } from "../domain/Fleet.ts"
import { GetMetrics, GetPlane, ListNodes } from "../queries.ts"
import { FleetApi } from "../services/FleetApi.ts"
import { AppRoute, machineUrl } from "../routes.ts"
import { UpdateNode, updateDialog, updateResults } from "./machines/UpdateNode.ts"

const Filter = Schema.Literals(["All", "Online", "Offline"])

export const MachinesPageMessage = UiSchema.TaggedEnum({
  Filtered: { filter: Filter },
  ConfirmedUpdate: { id: Schema.String },
  ...updateResults,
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

const osNames: Record<string, string> = { darwin: "macOS", windows: "Windows", linux: "Linux" }

const RowMessage = UiSchema.TaggedEnum({ ToggleTags: {}, ClickedUpdate: {}, CancelUpdate: {}, ConfirmUpdate: {} })
const RowEvents = UiSchema.TaggedEnum({ ConfirmedUpdate: { id: Schema.String } })

const MachineRow = Html.component({
  name: "MachineRow",
  props: Schema.Struct({ node: NodeStatus, index: Schema.Number, stale: Schema.Boolean, local: Schema.Boolean, busy: Schema.Boolean }),
  model: Schema.Struct({ expanded: Schema.Boolean, confirming: Schema.Boolean }),
  events: RowEvents,
  message: RowMessage,
  queries: { metrics: { query: GetMetrics, args: ({ props }) => ({ id: props.node.id, window: "1m" as const }) } }
}).make({
  init: () => ({ expanded: false, confirming: false }),
  update: {
    ToggleTags: ($) => $.evolve({ expanded: !$.model.expanded }),
    ClickedUpdate: ($) => $.evolve({ confirming: true }),
    CancelUpdate: ($) => $.evolve({ confirming: false }),
    ConfirmUpdate: ($) => $.evolve({ confirming: false }).emit(RowEvents.ConfirmedUpdate({ id: $.props.node.id }))
  },
  view: (h, { expanded, confirming }) => {
    const { node, index, stale, local, busy } = h.props
    const p = node.profile
    const tags = (node.tags ?? []).filter((tag) => tag !== "plane")
    if (local || node.tags?.includes("plane")) tags.unshift("plane")
    // Count in ch, reserving a gap and the ellipsis when tags overflow.
    let width = 0
    let shown = 0
    for (const tag of tags) {
      width += tag.length + (width ? 1.5 : 0)
      if (width + 1.5 + 1 <= 22.5) shown++
    }
    const more = width > 22.5 ? tags.length - shown : 0
    const account = `Agent runs as ${p?.os === "windows" ? "SYSTEM" : p?.run_as}`
    const update = busy ? "Updating…" : node.update_target ? `Update to ${node.update_target}` : "Update available"
    const tip = (text: string) => h.span.class("tip-text").attr("aria-hidden", "true").children(text)
    const os = p?.os ?? ""
    const label = p?.os_version || osNames[os] || os || "Unknown OS"
    const system = os === "linux" ? `linux ${label}` : os
    const path = osLogos.find(([pattern]) => pattern.test(system))?.[1] ?? "M1 3h22v15H13v2h4v2H7v-2h4v-2H1ZM3 5v11h18V5Z"
    const result = latest(h.queries.metrics)
    const sample = AsyncResult.isSuccess(result) ? result.value.latest : null
    const disk = sample?.disks?.find(({ path }) => path === "/" || /^c:[\\/]?$/i.test(path))
    const reading = (label: string, percent?: number) => h.td.attr("data-label", label).children(
      h.div.class("reading").children(
        h.code(percent === undefined ? "—" : `${Number(percent.toFixed(1))}%`),
        percent !== undefined && h.div.class("disk-bar").children(
          h.div.style({ width: `${percent}%`, backgroundColor: machineColor(index) })
        )
      )
    )
    return h.tr.children(
      h.td(h.div.class("host-line").children(
        MachineTile(h, index),
        h.div.class("status").children(
          h.a.attr("href", machineUrl(node.id)).class("machine").children(node.hostname),
          runsAsRoot(p) && h.span.class("danger", "tip").attrs({ role: "img", tabindex: "0", "aria-label": account })
            .children(Icon(h, "M12 2 3 6v5c0 5 4 9 9 11 5-2 9-6 9-11V6ZM12 8v5m0 3v.2"), tip(account)),
          !local && (node.update_available || busy) ? [
            h.button.class("version-update", "tip").attrs({ type: "button", "aria-label": update })
              .disabled(!node.online || busy).on("click", RowMessage.ClickedUpdate())
              .children(busy ? update : Icon(h, downloadIcon),
                tip(node.online ? update : `${update} when the machine is back online`)),
            updateDialog(h, node, confirming, RowMessage.CancelUpdate(), RowMessage.ConfirmUpdate())
          ] : node.newer_than_plane && Badge(h, "neutral").children("newer than plane")
        ),
        h.span.class("status").children(
          StatusDot(h, node.online, stale), statusText(node, stale),
          AsyncResult.isSuccess(result) && h.span(sampleAge(result.value.at, node.online && !stale && !staleData(h.queries.metrics))),
          AsyncResult.isFailure(result) && "Metrics unavailable"
        )
      )),
      h.td.class("os").children(
        h.span.class("tip").attrs({ role: "img", tabindex: "0", "aria-label": label }).children(Icon(h, path), tip(label))
      ),
      reading("CPU", sample?.cpu),
      reading("Memory", sample?.mem_total ? 100 * sample.mem_used / sample.mem_total : undefined),
      reading("Disk", disk?.total ? 100 * disk.used / disk.total : undefined),
      h.td(sample ? h.div.class("rates").children(
        h.code(`↓ ${bytes(sample.net_in)}/s`), h.code(`↑ ${bytes(sample.net_out)}/s`)
      ) : "—"),
      h.td.class("machine-tags").children(
        tags.length > 0 && h.div.children(
          tags.map((tag, i) => tag === "plane" ? PlaneHostTag(h) :
            h.span.key(tag).class("tag", more && !expanded && i >= shown ? "extra" : "").children(tag)),
          more > 0 && h.button.attrs({
            "aria-expanded": expanded ? "true" : "false",
            "aria-label": expanded ? "Collapse tags" : `Show ${more} more ${more === 1 ? "tag" : "tags"}`
          }).on("click", RowMessage.ToggleTags()).children(expanded ? "Less" : "…")
        )
      )
    )
  }
})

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
    ConfirmedUpdate: ($, { id }) => $.evolve({ notice: null, error: null }).run(UpdateNode.make({ id })),
    SucceededUpdateNode: ($, { message }) => $.evolve({ notice: message }),
    FailedUpdateNode: ($, { reason }) => $.evolve({ error: reason }),
    ClickedUpdateAll: ($, { nodes }) => $.evolve({ notice: null, error: null }).run(UpdateAllNodes.make({ nodes })),
    FinishedUpdateAll: ($, { error, notice }) => $.evolve({ notice, error })
  },
  head: () => [Head.title("Machines")],
  view: (h, model) => {
    const plane = latest(h.queries.plane)
    const localId = AsyncResult.isSuccess(plane) ? plane.value.local_node_id : undefined
    const stale = staleData(h.queries.nodes) !== undefined
    const result = latest(h.queries.nodes)
    const nodes = AsyncResult.isSuccess(result) ? result.value : []
    const online = nodes.filter((n) => n.online).length
    const updatable = updatableNodes(nodes, localId)
    const updatingAll = h.isRunning(UpdateAllNodes)
    const addMachine = h.a.attr("href", AppRoute.print(AppRoute.Add())).class(nodes.length ? "add-machine" : "button primary")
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
          h.button.attr("type", "button").class("version-update").disabled(updatingAll)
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
            : h.table.class("table", "roster", "machines").children(
                h.thead(h.tr(
                  h.th("Machine"), h.th("OS"),
                  h.th("CPU"), h.th("Memory"), h.th("System disk"), h.th("Network"), h.th("Tags")
                )),
                h.tbody(visible.map((node) => MachineRow(h, {
                  key: node.id,
                  props: { node, index: nodes.indexOf(node), stale, local: node.id === localId, busy: h.isRunning(UpdateNode, { id: node.id }) },
                  onEmit: { ConfirmedUpdate: ({ id }) => MachinesPageMessage.ConfirmedUpdate({ id }) }
                })))
              )
      })
    )
  }
})

export const MachinesPage = MachinesPageNoDeps.pipe(
  Component.provide(
    Layer.mergeAll(ListNodes.layer, GetMetrics.layer, GetPlane.layer, UpdateNode.layer, UpdateAllNodes.layer).pipe(Layer.provide(FleetApi.layerHttp))
  )
)
