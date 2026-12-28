import { Command, Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Effect, Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { ago, bytes, failureMessage, Icon, latest, machineColor, MachineTile, staleData, StaleNotice } from "../components/view.ts"
import { ApiError, AuditTag, AutoScan, NodeDisks, PlaneInfo, PlaneTag, StorageResult } from "../domain/Fleet.ts"
import { GetDiskHistory, GetKeptScans, GetPlane, ListNodes, ListStorage } from "../queries.ts"
import { machineUrl } from "../routes.ts"
import { FleetApi } from "../services/FleetApi.ts"

const Msg = UiSchema.TaggedEnum({
  Toggle: {},
  Open: { root: Schema.String },
  Close: {},
  Edit: { path: Schema.String },
  Elevate: { checked: Schema.Boolean },
  Scan: { elevate: Schema.Boolean },
  Finished: { result: StorageResult },
  Failed: { error: Schema.String }
})

class ScanDirectory extends Command.Service<ScanDirectory>()("storage/ScanDirectory", {
  args: { id: Schema.String, path: Schema.String, elevate: Schema.Boolean },
  success: Msg,
  invalidates: () => [AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id, path, elevate }) => api.scan(id, path, elevate).pipe(Effect.match({
      onSuccess: (result) => Msg.Finished({ result }),
      onFailure: (e) => Msg.Failed({ error: e.message })
    }))
  }))
}

const closed = { root: null, path: "", elevate: false, result: null, error: null }

const MachineStorage = Html.component({
  name: "MachineStorage",
  props: Schema.Struct({ node: NodeDisks, index: Schema.Number, hasAutoScan: Schema.Boolean, elevation: Schema.String, stale: Schema.Boolean }),
  model: Schema.Struct({
    expanded: Schema.Boolean,
    root: Schema.NullOr(Schema.String),
    path: Schema.String,
    elevate: Schema.Boolean,
    result: Schema.NullOr(StorageResult),
    error: Schema.NullOr(Schema.String)
  }),
  message: Msg,
  queries: {
    scans: {
      query: GetKeptScans,
      args: ({ props, model }) => props.hasAutoScan && model.expanded && model.root !== null && !model.result
        ? { id: props.node.id } : undefined
    },
    history: {
      query: GetDiskHistory,
      args: ({ props, model }) => model.expanded && props.node.disks.length ? { id: props.node.id } : undefined
    }
  }
}).make({
  init: () => ({ ...closed, expanded: false }),
  update: {
    Toggle: ($) => $.evolve({ expanded: !$.model.expanded }),
    Open: ($, { root }) => $.evolve({ ...closed, root, path: root }),
    Close: ($) => $.evolve(closed),
    Edit: ($, { path }) => $.evolve({ path }),
    Elevate: ($, { checked }) => $.evolve({ elevate: checked }),
    Scan: ($, { elevate }) => $.evolve({ result: null, error: null }).run(
      ScanDirectory.make({ id: $.props.node.id, path: $.model.path, elevate })
    ),
    Finished: ($, { result }) => $.evolve({ result }),
    Failed: ($, { error }) => $.evolve({ error })
  },
  view: (h, model) => {
    const { node, index, elevation, stale } = h.props
    const running = h.isRunning(ScanDirectory)
    const canElevate = elevation === "always" || elevation === "approve"
    const scans = latest(h.queries.scans)
    const kept = !model.result && AsyncResult.isSuccess(scans)
      ? scans.value.find((scan) => scan.disk === model.root) : undefined
    const result = model.result ?? kept
    const entries = result?.entries ?? []
    const bar = (percent: number) => h.div.class("disk-bar").children(
      h.div.style({ width: `${percent}%`, backgroundColor: machineColor(index) })
    )
    const growth = (path: string) => {
      const history = latest(h.queries.history)
      if (AsyncResult.isInitial(history)) return "Loading history…"
      if (AsyncResult.isFailure(history)) return "History unavailable"
      // Only compare the current run of samples for this mount path.
      let first
      let last
      for (const point of history.value.history) {
        const disk = point.disks?.find((d) => d.path === path)
        last = disk && { at: point.at, used: disk.used }
        first = last && (first ?? last)
      }
      if (!first || !last || first === last) return "No history yet"
      const change = last.used - first.used
      const duration = ago(first.at, Date.parse(last.at))
      const sign = change > 0 ? "+" : change < 0 ? "−" : ""
      return [
        h.code(`${sign}${bytes(Math.abs(change))}`), " in ", h.code(duration),
        !stale && staleData(h.queries.history) !== undefined && " (cached)"
      ]
    }
    const status = [
      stale ? "Status unknown" : !node.online ? "Offline" : "",
      node.at === undefined ? "No sample yet" : node.stale ? `Sample ${ago(node.at)} ago` : ""
    ].filter(Boolean).join(" · ")
    const sum = (key: "used" | "total" | "free") => node.disks.reduce((n, disk) => n + disk[key], 0)
    const total = sum("total")
    const used = sum("used")
    const amount = (label: string, size: number) => h.td.attr("data-label", label).class("right")
      .children(h.code(node.disks.length ? bytes(size) : "—"))
    const expanded = model.expanded && node.disks.length > 0
    const scanButton = (path: string) => {
      const open = model.root === path
      const label = `${open ? "Close scan for" : "Scan"} ${path} on ${node.hostname}`
      const reason = running ? "Scan in progress" : open ? undefined
        : stale ? "Plane not answering" : !node.online ? `${node.hostname} is offline` : undefined
      return h.button.attr("type", "button").disabled(reason !== undefined)
        .attr("aria-label", label).attr("title", reason ?? label).attr("aria-expanded", open ? "true" : "false")
        .on("click", open ? Msg.Close() : Msg.Open({ root: path }))
        .children(Icon(h, "M9 19H2V4h7l2 3h11v5M19 15a4 4 0 1 1-8 0 4 4 0 1 1 8 0M18 18l4 4"))
    }
    const summary = h.tr.children(
      h.td(h.div.class("host-line").children(
        MachineTile(h, index),
        h.a.class("machine").attr("href", machineUrl(node.id)).children(node.hostname),
        status && h.span.class("status").children(status)
      )),
      h.td(total > 0 && bar(100 * used / total)),
      amount("Total", total), amount("Used", used), amount("Free", sum("free")),
      h.td.class("disk-toggle").children(node.disks.length > 0 &&
        h.button.attr("type", "button").attr("aria-label", `Volumes on ${node.hostname}`)
          .attr("aria-expanded", expanded ? "true" : "false").on("click", Msg.Toggle())
          .children(Icon(h, "M9 6l6 6-6 6"))
      )
    )
    const detail = () =>
      h.tr.key("scan").class("disk-detail").children(h.td.attr("colspan", "6").children(
        h.div.class("disk-scan").children(
          h.div.class("actions").children(
            h.input.attr("aria-label", "Directory path").value(model.path).disabled(running)
              .on("input", ({ value }) => Msg.Edit({ path: value })),
            canElevate && h.label(
              h.input.attr("type", "checkbox").checked(model.elevate).disabled(running)
                .on("change", ({ checked }) => Msg.Elevate({ checked })),
              elevation === "approve" ? "Elevated (needs approval)" : "Elevated"
            ),
            h.button.class("button", "primary").disabled(running || stale || !node.online || !model.path)
              .on("click", Msg.Scan({ elevate: canElevate && model.elevate })).children(running ? "Scanning…" : "Run scan")
          ),
          h.p.class("muted").attr("role", "status").children("One scan per machine at a time. Allow up to 35 seconds, plus any approval wait."),
          model.error !== null && h.p.class("error").attr("role", "alert").children(model.error),
          result && [
            h.div.class("section-head").children(
              h.h2("Largest entries in ", h.code(result.path)),
              h.div(kept && `Automatic scan, ${ago(kept.at)} ago · `, result.elevated && "Elevated · ", h.code(bytes(result.total)), " measured")
            ),
            h.p.class(result.partial || result.unreadable ? "notice" : "muted").children(
              result.partial ? "Partial scan. Try a smaller folder. " : "Scan complete. ",
              `${result.unreadable} unreadable.`
            ),
            entries.length === 0 && h.p("No entries measured."),
            ...entries.map((entry) => h.div.key(entry.name).class("disk-entry").children(
              h.code(entry.name), bar(100 * entry.size / Math.max(1, entries[0]!.size)), h.code(bytes(entry.size))
            ))
          ]
        )
      ))
    return h.tbody.children(
      summary,
      expanded && node.disks.flatMap((disk) => [
        h.tr.key(disk.path).class("disk-row").children(
          h.td(h.code(disk.path)),
          h.td(
            bar(disk.percent),
            h.div.class("disk-usage", "muted").children(
              h.span(growth(disk.path)),
              h.code.class(disk.percent >= 90 ? "warn" : "").children(`${disk.percent.toFixed(1)}% full`)
            )
          ),
          amount("Total", disk.total), amount("Used", disk.used), amount("Free", disk.free),
          h.td.class("disk-action").children(scanButton(disk.path))
        ),
        model.root === disk.path && detail()
      ])
    )
  }
})

const intervals = [[30, "every 30 minutes"], [60, "every hour"], [360, "every 6 hours"], [1440, "every day"]] as const
const Filter = Schema.Literals(["All machines", "Low storage"])
const AutoScanChange = Schema.Union([
  Schema.Struct({ enabled: Schema.Boolean }),
  Schema.Struct({ every_minutes: Schema.Number })
])
const PageMsg = UiSchema.TaggedEnum({
  Filtered: { filter: Filter },
  SetAuto: { settings: AutoScanChange },
  Saved: { error: Schema.NullOr(Schema.String) }
})

class SetAutoScan extends Command.Service<SetAutoScan>()("storage/SetAutoScan", {
  args: { settings: AutoScanChange, plane: PlaneInfo },
  success: AutoScan,
  error: ApiError,
  invalidates: () => [PlaneTag, AuditTag],
  writes: (auto_scan, { plane }) => [GetPlane.set({}, { ...plane, auto_scan })]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ settings }) => api.setAutoScan(settings)
  }))
}

export const StoragePage = Html.component({
  name: "StoragePage",
  model: Schema.Struct({ filter: Filter, error: Schema.NullOr(Schema.String) }),
  message: PageMsg,
  queries: {
    plane: { query: GetPlane, args: () => ({}) },
    storage: { query: ListStorage, args: () => ({}) },
    nodes: { query: ListNodes, args: () => ({}) }
  }
}).make({
  init: () => ({ filter: "All machines", error: null }),
  update: {
    Filtered: ($, { filter }) => $.evolve({ filter }),
    SetAuto: ($, { settings }) => {
      const plane = latest($.queries.plane)
      if (!AsyncResult.isSuccess(plane)) return $
      return $.evolve({ error: null }).run(
        SetAutoScan.make({ settings, plane: plane.value }).pipe(Command.match({
          onSuccess: () => PageMsg.Saved({ error: null }),
          onFailure: (e) => PageMsg.Saved({ error: e.message })
        }))
      )
    },
    Saved: ($, { error }) => $.evolve({ error })
  },
  head: () => [Head.title("Storage")],
  view: (h, model) => {
    const plane = latest(h.queries.plane)
    const auto = AsyncResult.isSuccess(plane) ? plane.value.auto_scan : undefined
    const nodes = latest(h.queries.nodes)
    const roster = AsyncResult.isSuccess(nodes) ? nodes.value : []
    const stale = staleData(h.queries.storage) !== undefined
    const disabled = h.isRunning(SetAutoScan) || stale
    const result = latest(h.queries.storage)
    const all = AsyncResult.isSuccess(result) ? result.value : []
    const low = all.filter((node) => node.disks.some((disk) => disk.percent >= 90))
    const visible = model.filter === "All machines" ? all : low

    return h.div.class("page").children(
      h.h1("Storage"),
      StaleNotice(h, h.queries.storage),
      all.length > 0 && h.div.class("toolbar").children(
        h.div.class("filters", "storage-filters").children(Filter.literals.map((filter) =>
          h.button.key(filter).class("tab").attr("aria-pressed", model.filter === filter ? "true" : "false")
            .on("click", PageMsg.Filtered({ filter })).children(
              filter === "Low storage" && low.length > 0 && Icon(h, "M12 3 1.5 21h21L12 3ZM12 9v5m0 3v.2"),
              filter, h.span.class("mono").children(String(filter === "All machines" ? all.length : low.length))
            )
        )),
        auto && h.div.class("auto-scan").children(
          h.label.attr("for", "auto-scan").children("Automatic scans"),
          h.div.class("scan-interval").children(
            h.select.attr("aria-label", "Automatic scan interval").disabled(disabled)
              .on("change", ({ value }) => PageMsg.SetAuto({ settings: { every_minutes: Number(value) } }))
              .children(intervals.map(([minutes, label]) =>
                h.option.attr("value", String(minutes)).selected(auto.every_minutes === minutes).children(label)
              )),
            Icon(h, "M6 9l6 6 6-6")
          ),
          h.button.attr("id", "auto-scan").attr("role", "switch").attr("aria-checked", String(auto.enabled))
            .disabled(disabled).on("click", PageMsg.SetAuto({ settings: { enabled: !auto.enabled } }))
        )
      ),
      model.error && h.p.class("error").attr("role", "alert").children(model.error),
      AsyncResult.match(result, {
        onInitial: () => h.p("Loading storage…"),
        onFailure: ({ cause }) => h.p.class("error").attr("role", "alert").children(failureMessage(cause)),
        onSuccess: () => all.length === 0 ? h.p("No machines yet.")
          : visible.length === 0 ? h.p.class("muted").children("No disks reported at 90% full or higher.")
          : h.table.class("table", "roster", "storage").children(
            h.thead(h.tr(
              h.th("Machine"),
              h.th(h.div.class("disk-scale").children(["0", "25", "50", "75", "100%"].map((n) => h.code(n)))),
              h.th.class("right").children("Total"), h.th.class("right").children("Used"), h.th.class("right").children("Free"), h.th()
            )),
            visible.map((node) => {
              const index = roster.findIndex((n) => n.id === node.id)
              return MachineStorage(h, {
                key: node.id, props: { node, index, hasAutoScan: !!auto, stale, elevation: roster[index]?.profile?.elevation ?? "" }
              })
            })
          )
      })
    )
  }
}).pipe(Component.provide(
  Layer.mergeAll(
    ListStorage.layer, ListNodes.layer, GetPlane.layer, SetAutoScan.layer,
    GetDiskHistory.layer, GetKeptScans.layer, ScanDirectory.layer
  ).pipe(Layer.provide(FleetApi.layerHttp))
))
