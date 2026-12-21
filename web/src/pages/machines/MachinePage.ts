import { Command, Component, Head, Router, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Select } from "@effect/ui-kit"
import { Effect, Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { ago, Badge, bytes, machineColor, sampleAge, elevationItems, elevationLabel, failureMessage, formatTime, latest, staleData, StaleNotice, MachineTile, PlaneHostTag, StatusDot, statusText } from "../../components/view.ts"
import { AuditTag, MetricWindow, type NodeStatus, NodesTag, type Profile, runsAsRoot } from "../../domain/Fleet.ts"
import { GetMetrics, GetPlane, ListAudit, ListNodes } from "../../queries.ts"
import { AppRoute } from "../../routes.ts"
import { FleetApi } from "../../services/FleetApi.ts"

export const MachinePageMessage = UiSchema.TaggedEnum({
  SelectedWindow: { window: MetricWindow },
  UpdatedNote: { note: Schema.String },
  ClickedSaveNote: {},
  ClickedDiscardNote: {},
  SucceededSaveNote: {},
  FailedSaveNote: { reason: Schema.String },
  UpdatedTags: { tags: Schema.String },
  SubmittedTags: {},
  SucceededSaveTags: {},
  FailedSaveTags: { reason: Schema.String },
  ChangedElevationMenu: { open: Schema.Boolean },
  PickedElevation: { value: Schema.String },
  SucceededSetElevation: { elevation: Schema.String },
  FailedSetElevation: { reason: Schema.String },
  ClickedUpdate: {},
  ClickedCancelUpdate: {},
  ClickedConfirmUpdate: {},
  SucceededUpdateNode: { message: Schema.String },
  FailedUpdateNode: { reason: Schema.String },
  ClickedRevoke: {},
  ClickedCancelRevoke: {},
  ClickedConfirmRevoke: {},
  SucceededRevokeNode: {},
  FailedRevokeNode: { reason: Schema.String }
})

export class SaveNote extends Command.Service<SaveNote>()("machines/SaveNote", {
  args: { id: Schema.String, note: Schema.String },
  success: MachinePageMessage,
  invalidates: () => [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id, note }) =>
      api.setNote(id, note).pipe(Effect.match({
        onSuccess: () => MachinePageMessage.SucceededSaveNote(),
        onFailure: (e) => MachinePageMessage.FailedSaveNote({ reason: e.message })
      }))
  }))
}

export class SaveTags extends Command.Service<SaveTags>()("machines/SaveTags", {
  args: { id: Schema.String, tags: Schema.Array(Schema.String) },
  success: MachinePageMessage,
  invalidates: () => [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id, tags }) =>
      api.setTags(id, tags).pipe(Effect.match({
        onSuccess: () => MachinePageMessage.SucceededSaveTags(),
        onFailure: (e) => MachinePageMessage.FailedSaveTags({ reason: e.message })
      }))
  }))
}

export class SetElevation extends Command.Service<SetElevation>()("machines/SetElevation", {
  args: { id: Schema.String, elevation: Schema.String },
  success: MachinePageMessage,
  mode: "switch",
  invalidates: () => [NodesTag, AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ elevation, id }) =>
      api.setElevation(id, elevation).pipe(Effect.match({
        onSuccess: (res) => MachinePageMessage.SucceededSetElevation({ elevation: res.elevation }),
        onFailure: (e) => MachinePageMessage.FailedSetElevation({ reason: e.message })
      }))
  }))
}

export class UpdateNode extends Command.Service<UpdateNode>()("machines/UpdateNode", {
  args: { id: Schema.String },
  success: MachinePageMessage,
  invalidates: () => [NodesTag, AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) =>
      api.updateNode(id).pipe(Effect.match({
        onSuccess: (res) =>
          MachinePageMessage.SucceededUpdateNode({
            message: res.restarting
              ? `Updated from ${res.from} to ${res.to ?? "the plane's build"}; the node is back online.`
              : res.to !== undefined && res.to !== res.from
              ? `Runs ${res.from}, newer than ${res.to} that the plane hands out; left as it is.`
              : `Already on ${res.from}.`
          }),
        onFailure: (e) => MachinePageMessage.FailedUpdateNode({ reason: e.message })
      }))
  }))
}

export class RevokeNode extends Command.Service<RevokeNode>()("machines/RevokeNode", {
  args: { id: Schema.String },
  success: MachinePageMessage,
  invalidates: () => [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) =>
      api.revoke(id).pipe(Effect.match({
        onSuccess: () => MachinePageMessage.SucceededRevokeNode(),
        onFailure: (e) => MachinePageMessage.FailedRevokeNode({ reason: e.message })
      }))
  }))
}

// Tags as typed: "web, prod db" is ["web", "prod", "db"].
const parseTags = (text: string): ReadonlyArray<string> =>
  text.split(/[\s,]+/).map((t) => t.trim().toLowerCase()).filter((t) => t !== "" && t !== "plane")

const MachinePageDef = Html.component({
  name: "MachinePage",
  props: Schema.Struct({ id: Schema.String }),
  model: Schema.Struct({
    window: MetricWindow,
    // null while the user hasn't edited, so the saved value shows.
    noteDraft: Schema.NullOr(Schema.String),
    tagsDraft: Schema.NullOr(Schema.String),
    elevationOpen: Schema.Boolean,
    confirmingUpdate: Schema.Boolean,
    confirmingRevoke: Schema.Boolean,
    notice: Schema.NullOr(Schema.String),
    error: Schema.NullOr(Schema.String)
  }),
  message: MachinePageMessage,
  queries: {
    metrics: { query: GetMetrics, args: ({ props, model }) => ({ id: props.id, window: model.window }) },
    nodes: { query: ListNodes, args: () => ({}) },
    plane: { query: GetPlane, args: () => ({}) },
    audit: { query: ListAudit, args: ({ props }) => ({ node: props.id, limit: 5 }) }
  }
})

const nodeOf = (nodes: AsyncResult.AsyncResult<ReadonlyArray<NodeStatus>, unknown>, id: string) =>
  AsyncResult.isSuccess(nodes) ? nodes.value.find((n) => n.id === id) : undefined

const ProfileList = MachinePageDef.fragment((h, node: NodeStatus) => {
  const p: Profile = node.profile ?? {}
  const row = (label: string, value: string | undefined) =>
    value !== undefined && value !== "" && h.div.key(label).children(h.dt(label), h.dd.class("mono").children(value))
  const toolchains = Object.entries(p.toolchains ?? {}).sort(([a], [b]) => a.localeCompare(b))
  return h.section.children(
    h.h2("Technical details"),
    h.dl.class("facts").children(
      row("Architecture", p.arch),
      row("Kernel", p.kernel),
      row("CPUs", p.cpus?.toString()),
      toolchains.length > 0 && h.div.key("toolchains").children(
        h.dt("Toolchains"),
        h.dd.class("chips").children(toolchains.map(([name, v]) => h.span.key(name).class("tag").children(`${name} ${v}`)))
      ),
      (p.package_managers ?? []).length > 0 && h.div.key("pm").children(
        h.dt("Package managers"),
        h.dd.class("chips").children((p.package_managers ?? []).map((m) => h.span.key(m).class("tag").children(m)))
      ),
      (p.services ?? []).length > 0 && h.div.key("services").children(
        h.dt("Services"),
        h.dd(h.details(
          h.summary(`${(p.services ?? []).length} running`),
          h.p.class("mono", "small").children((p.services ?? []).join(", "))
        ))
      )
    ),
    h.details.class("hint").children(
      h.summary("Paths, identifiers and key"),
      h.dl.class("facts").children(
        row("Shell", p.shell),
        row("Workspace", p.workspace),
        row("Node ID", node.id),
        row("Tailscale device", node.tailscale_id),
        row("Key", node.key_fingerprint),
        row("Paired", formatTime(node.paired_at))
      )
    )
  )
})

const ElevationValue = MachinePageDef.fragment((h, node: NodeStatus, open: boolean) => {
  const value = node.profile?.elevation
  if (!value) return h.span.attr("title", "This node cannot run elevated commands.").children("No supervisor")
  const reason = node.profile?.elevation_locked
    ? "Locked by an admin. On this machine, run fleet node config --elevation <setting> to change it."
    : !node.online ? "The machine must be online to change elevation."
    : h.isRunning(SetElevation) ? "Saving elevation…" : undefined
  if (reason) return h.span.attr("title", reason).children(elevationLabel(value))
  return Select(h, {
    props: { open, value, items: elevationItems, alignItemWithTrigger: false, align: "end", sideOffset: 8 },
    onEmit: {
      RequestedOpen: () => MachinePageMessage.ChangedElevationMenu({ open: true }),
      RequestedClose: () => MachinePageMessage.ChangedElevationMenu({ open: false }),
      Picked: ({ value }) => MachinePageMessage.PickedElevation({ value: String(value) }),
      Settled: () => undefined
    },
    view: (select) => h.div(
      select.trigger(h.button.class("elevation-trigger").attr("aria-label", `Elevation for ${node.hostname}`))
        .children(select.value(h.span)),
      select.positioner(h.div.class("elevation-menu")).children(
        select.popup(h.div).children(
          elevationItems.map(({ help, label, value }) =>
            select.item({ element: h.div, value }).children(
              select.itemText(h.div).children(label),
              h.div.class("muted", "small").children(help)
            )
          )
        )
      )
    )
  })
})

const updateLabel = (node: NodeStatus) => `Update ${node.hostname} to ${node.update_target ?? "the plane’s build"}`

const VersionRow = MachinePageDef.fragment((h, node: NodeStatus, isLocal: boolean, planeVersion: string | undefined) => {
  const busy = h.isRunning(UpdateNode)
  const version = node.profile?.software ?? "unknown"
  return h.div(
    h.dt("Node version"),
    h.dd.class("actions", "small").children(
      !isLocal && node.update_available === true
        ? h.button.attr("type", "button").class("version-update", "mono", "danger").disabled(!node.online || busy)
          .attr("aria-label", busy ? "Updating…" : updateLabel(node))
          .attr("title", node.online ? updateLabel(node) : "This machine is offline. Connect it to update.")
          .on("click", MachinePageMessage.ClickedUpdate())
          .children(busy ? "Updating…" : version)
        : h.code(version),
      !isLocal && node.newer_than_plane === true && h.span.class("muted")
        .attr("title", `${planeVersion ? `The plane runs ${planeVersion}. ` : ""}Node releases can ship without a plane update.`)
        .children("Newer than the plane")
    )
  )
})

const noteView = MachinePageDef.fragment((h, node: NodeStatus, draft: string | null) => {
  const saved = node.note ?? ""
  const value = draft ?? saved
  const dirty = draft !== null && draft !== saved
  return h.section.children(
    h.h2("Agent instructions"),
    h.p.class("muted").children("Agents read ", h.code("FLEET.md"), " before acting on this machine."),
    h.textarea.class("note").attrs({ "aria-label": "Agent instructions", rows: "8", spellcheck: "false" })
      .attr("placeholder", "# " + node.hostname + "\n\nWhat agents should know before acting here.")
      .value(value)
      .on("input", ({ value }) => MachinePageMessage.UpdatedNote({ note: value }))
      .on("keydown", ({ ctrl, key, meta }) =>
        (ctrl || meta) && key === "s" ? MachinePageMessage.ClickedSaveNote() : undefined, { preventDefault: true }),
    h.div.class("actions").children(
      h.button.attr("type", "button").class("button", "primary").disabled(!dirty || h.isRunning(SaveNote))
        .on("click", MachinePageMessage.ClickedSaveNote())
        .children(h.isRunning(SaveNote) ? "Saving…" : "Save"),
      dirty && h.button.attr("type", "button").class("button").on("click", MachinePageMessage.ClickedDiscardNote())
        .children("Discard")
    )
  )
})

const tagsView = MachinePageDef.fragment((h, node: NodeStatus, draft: string | null, isLocal: boolean) => {
  const saved = (node.tags ?? []).filter((t) => t !== "plane").join(", ")
  return h.section.children(
    h.h2("Tags"),
    (node.tags?.includes("plane") || isLocal) && h.p.class("muted", "small").children(
      PlaneHostTag(h), "Built in and permanent wherever the plane runs. Agents select it with ", h.code("tag:plane"), "."
    ),
    h.p.class("muted").children("Agents can pick machines by tag, and secrets can be scoped to one."),
    h.form.class("inline").on("submit", MachinePageMessage.SubmittedTags()).children(
      h.input.attrs({ "aria-label": "Tags", placeholder: "linux, ci" }).value(draft ?? saved)
        .on("input", ({ value }) => MachinePageMessage.UpdatedTags({ tags: value })),
      h.button.attr("type", "submit").class("button")
        .disabled(draft === null || draft === saved || h.isRunning(SaveTags)).children("Save tags")
    )
  )
})

const activityView = MachinePageDef.fragment((h) =>
  h.section.children(
    h.div.class("section-head").children(
      h.h2("Recent agent activity"),
      h.a.attr("href", AppRoute.print(AppRoute.Audit())).children("Full audit log")
    ),
    AsyncResult.match(h.queries.audit, {
      onInitial: () => h.p.class("muted").children("Loading…"),
      onFailure: ({ cause }) => h.p.class("error").children(failureMessage(cause)),
      onSuccess: ({ value: entries }) =>
        entries.length === 0
          ? h.p.class("muted").children("No tool calls yet.")
          : h.ul.class("activity").children(entries.map((e) =>
            h.li.key(String(e.id)).children(
              h.span.class("muted", "mono").children(`${ago(e.at)} ago`),
              h.span.class("tool").children(e.tool.replace(/^fleet\./, "")),
              e.elevated === true ? Badge(h, "warn").children("elevated") : h.span(),
              h.code.class("cmd").attr("title", e.command ?? "").children(e.command ?? ""),
              e.error !== undefined
                ? Badge(h, "danger").children("error")
                : e.exit_code !== undefined
                ? Badge(h, e.exit_code === 0 ? "good" : "danger").children(`exit ${e.exit_code}`)
                : h.span()
            )
          ))
    })
  ))

const resourcesView = MachinePageDef.fragment((h, node: NodeStatus, index: number, stale: boolean, selected: string) => {
  const result = latest(h.queries.metrics)
  const color = machineColor(index)
  return h.section.children(
    h.div.class("section-head").children(
      h.h2("Resources"),
      h.div.class("filters").children(MetricWindow.literals.map((window) =>
        h.button.key(window).class("tab").attr("aria-pressed", selected === window ? "true" : "false")
          .on("click", MachinePageMessage.SelectedWindow({ window })).children(window)))
    ),
    !stale && StaleNotice(h, h.queries.metrics),
    AsyncResult.match(result, {
      onInitial: () => h.p.class("muted").children("Loading metrics…"),
      onFailure: ({ cause }) => h.p.class("error").children(failureMessage(cause)),
      onSuccess: ({ value: { latest: sample, at, history, window, step }, timestamp }) => {
        if (!sample) return h.p.class("muted").children("No sample yet")
        const age = sampleAge(at, node.online && !stale && !staleData(h.queries.metrics))
        const start = timestamp - window * 1000
        const ticks = [0, 0.25, 0.5, 0.75, 1].map((fraction) => {
          const date = new Date(start + fraction * window * 1000)
          return window > 86400 ? date.toLocaleDateString("en", { month: "short", day: "numeric" })
            : date.toTimeString().slice(0, 5)
        })
        const chart = (label: string, max: number, ceiling: string, ...lines: Array<{
          key: "cpu" | "load1" | "mem_used" | "net_in" | "net_out", value: string, stroke?: string
        }>) => h.div.children(
          h.div.class("chart-label").children(label, lines.map(({ value, stroke = color }) =>
            h.code.style({ color: stroke }).children(value))),
          history.length > 0 && h.div.class("plot").children(
            h.code(ceiling), h.code("0"),
            h.svg.attrs({ viewBox: "0 0 600 100", preserveAspectRatio: "none", "aria-label": label, role: "img" }).children(
              lines.map(({ key, stroke = color }) => {
                let previous = -Infinity
                let d = ""
                for (const point of history) {
                  const value = point[key]
                  if (value === undefined) continue
                  const time = Date.parse(point.at)
                  const x = Math.max(0, (time - start) / (window * 1000) * 600)
                  const y = 100 - value / Math.max(1, max) * 100
                  // Missing buckets break the line. A short dash keeps isolated samples visible.
                  d += time - previous > step * 1000 ? `M${x} ${y}h1` : `L${x} ${y}`
                  previous = time
                }
                return h.path.attrs({ d, stroke, "vector-effect": "non-scaling-stroke" })
              })
            )
          ),
          history.length > 0 && h.div.class("time-axis").children(ticks.map((tick) => h.code(tick)))
        )
        const cores = node.profile?.cpus
        const loadMax = Math.ceil(Math.max(cores ?? 1, ...history.map((p) => p.load1 ?? 0)))
        const memoryMax = Math.max(sample.mem_total, ...history.map((p) => p.mem_used))
        const rateMax = Math.max(1, ...history.flatMap((p) => [p.net_in, p.net_out]))
        const load = sample.load?.[0]
        return [
          age && h.p.class("muted").children(age),
          history.length === 0 && h.p.class("muted").children("No samples in this window"),
          h.div.class("charts").children(
            chart("CPU", 100, "100%", { key: "cpu", value: sample.cpu === undefined ? "—" : `${Math.round(sample.cpu)}%` }),
            load !== undefined && chart(cores ? `1 min load (${cores} cores)` : "1 min load", loadMax, String(loadMax),
              { key: "load1", value: load.toFixed(2) }),
            chart("Memory", memoryMax, bytes(memoryMax), { key: "mem_used", value: bytes(sample.mem_used) }),
            chart("Network", rateMax, `${bytes(rateMax)}/s`,
              { key: "net_in", value: `↓ ${bytes(sample.net_in)}/s` },
              { key: "net_out", value: `↑ ${bytes(sample.net_out)}/s`, stroke: "var(--warn)" })
          )
        ]
      }
    })
  )
})

const updateDialog = MachinePageDef.fragment((h, node: NodeStatus, open: boolean) =>
  h.dialog.class("dialog", "update-dialog").attr("aria-label", updateLabel(node)).modal(open)
    .on("cancel", MachinePageMessage.ClickedCancelUpdate())
    .on("close", MachinePageMessage.ClickedCancelUpdate())
    .children(
      h.h2(`${updateLabel(node)}?`),
      h.p("The supervisor checks the release, installs it and restarts the node. The node reconnects automatically."),
      h.div.class("actions").children(
        h.button.attr("type", "button").class("button").on("click", MachinePageMessage.ClickedCancelUpdate())
          .children("Cancel"),
        h.button.attr("type", "button").class("button", "primary").disabled(!node.online || h.isRunning(UpdateNode))
          .on("click", MachinePageMessage.ClickedConfirmUpdate()).children("Update")
      )
    ))

const revokeDialog = MachinePageDef.fragment((h, node: NodeStatus, open: boolean, isLocal: boolean) =>
  h.dialog.class("dialog").attr("aria-label", `Revoke ${node.hostname}?`).modal(open)
    .on("cancel", MachinePageMessage.ClickedCancelRevoke())
    .on("close", MachinePageMessage.ClickedCancelRevoke())
    .children(
      h.h2(`Revoke ${node.hostname}?`),
      h.p(
        "Its key is deleted and its connection dropped at once. To bring it back, install it again with a new token."
      ),
      isLocal && h.p.class("muted").children(
        "This is the plane's own machine; it stays removed until you delete the local-node folder in the plane's state directory."
      ),
      h.div.class("actions").children(
        h.button.attr("type", "button").class("button").on("click", MachinePageMessage.ClickedCancelRevoke())
          .children("Cancel"),
        h.button.attr("type", "button").class("button", "danger").disabled(h.isRunning(RevokeNode))
          .on("click", MachinePageMessage.ClickedConfirmRevoke()).children("Revoke")
      )
    ))

export const MachinePageNoDeps = MachinePageDef.make({
  init: () => ({ window: "24h", noteDraft: null, tagsDraft: null, elevationOpen: false, confirmingUpdate: false, confirmingRevoke: false, notice: null, error: null }),
  update: {
    SelectedWindow: ($, { window }) => $.evolve({ window }),
    UpdatedNote: ($, { note }) => $.evolve({ noteDraft: note }),
    ClickedSaveNote: ($) =>
      $.model.noteDraft === null
        ? $.model
        : $.evolve({ error: null, notice: null }).run(SaveNote.make({ id: $.props.id, note: $.model.noteDraft })),
    ClickedDiscardNote: ($) => $.evolve({ noteDraft: null }),
    SucceededSaveNote: ($) => $.evolve({ noteDraft: null, notice: "Agent instructions saved." }),
    FailedSaveNote: ($, { reason }) => $.evolve({ error: reason }),
    UpdatedTags: ($, { tags }) => $.evolve({ tagsDraft: tags }),
    SubmittedTags: ($) =>
      $.model.tagsDraft === null
        ? $.model
        : $.evolve({ error: null, notice: null })
          .run(SaveTags.make({ id: $.props.id, tags: parseTags($.model.tagsDraft) })),
    SucceededSaveTags: ($) => $.evolve({ tagsDraft: null, notice: "Tags saved." }),
    FailedSaveTags: ($, { reason }) => $.evolve({ error: reason }),
    ChangedElevationMenu: ($, { open }) => $.evolve({ elevationOpen: open }),
    PickedElevation: ($, { value }) =>
      $.evolve({ elevationOpen: false, error: null, notice: null }).run(SetElevation.make({ id: $.props.id, elevation: value })),
    SucceededSetElevation: ($, { elevation }) => $.evolve({ notice: `Elevation set to “${elevationLabel(elevation)}”.` }),
    FailedSetElevation: ($, { reason }) => $.evolve({ error: reason }),
    ClickedUpdate: ($) => $.evolve({ confirmingUpdate: true }),
    ClickedCancelUpdate: ($) => $.evolve({ confirmingUpdate: false }),
    ClickedConfirmUpdate: ($) =>
      $.evolve({ confirmingUpdate: false, error: null, notice: null }).run(UpdateNode.make({ id: $.props.id })),
    SucceededUpdateNode: ($, { message }) => $.evolve({ notice: message }),
    FailedUpdateNode: ($, { reason }) => $.evolve({ error: reason }),
    ClickedRevoke: ($) => $.evolve({ confirmingRevoke: true }),
    ClickedCancelRevoke: ($) => $.evolve({ confirmingRevoke: false }),
    ClickedConfirmRevoke: ($) => $.run(RevokeNode.make({ id: $.props.id })),
    SucceededRevokeNode: ($) =>
      $.evolve({ confirmingRevoke: false })
        .run(Router.push(AppRoute, AppRoute.Machines()).pipe(Command.asNoop)),
    FailedRevokeNode: ($, { reason }) => $.evolve({ confirmingRevoke: false, error: reason })
  },
  head: ({ props, queries }) => [Head.title(nodeOf(latest(queries.nodes), props.id)?.hostname ?? "Machine")],
  view: (h, model) => {
    const isLocal = AsyncResult.isSuccess(h.queries.plane) && h.queries.plane.value.local_node_id === h.props.id
    const planeVersion = AsyncResult.isSuccess(h.queries.plane) ? h.queries.plane.value.version : undefined
    const stale = staleData(h.queries.nodes) !== undefined
    return AsyncResult.match(latest(h.queries.nodes), {
      onInitial: () => h.p.class("muted").children("Loading…"),
      onFailure: ({ cause }) => h.p.class("error").attr("role", "alert").children(failureMessage(cause)),
      onSuccess: ({ value: nodes }) => {
        const node = nodes.find((n) => n.id === h.props.id)
        if (node === undefined) {
          return h.div.class("page").children(
            h.h1("Machine not found"),
            StaleNotice(h, h.queries.nodes),
            h.p("It may have been revoked."),
            h.a.attr("href", AppRoute.print(AppRoute.Machines())).children("All machines")
          )
        }
        const p = node.profile ?? {}
        return h.div.class("page").children(
          h.header.class("page-head").children(
            h.div.class("machine-head").children(
              h.a.attr("href", AppRoute.print(AppRoute.Machines())).class("back").children("← All machines"),
              h.h1.class("machine").children(MachineTile(h, nodes.indexOf(node)), node.hostname),
              h.p.class("machine-meta").children(
                StatusDot(h, node.online, stale), h.span(statusText(node, stale)),
                h.span(p.os_version ?? p.os ?? ""),
                (isLocal || node.tags?.includes("plane")) && PlaneHostTag(h)
              )
            ),
            h.dl.class("facts").children(
              VersionRow(h, node, isLocal, planeVersion),
              h.div(h.dt("Agent account"), h.dd.class("mono").children(p.run_as ?? "unknown")),
              h.div(h.dt("Elevation"), h.dd(ElevationValue(h, node, model.elevationOpen)))
            )
          ),
          StaleNotice(h, h.queries.nodes),
          runsAsRoot(p) && h.div.class("banner", "danger").attr("role", "alert").children(
            h.strong(`Agent commands run as ${p.run_as ?? "root"}.`),
            " There is no privilege separation on this machine. Reinstall it with a dedicated user unless you really need this."
          ),
          model.notice !== null && h.p.class("banner", "good").attr("role", "status").children(model.notice),
          model.error !== null && h.p.class("banner", "danger").attr("role", "alert").children(model.error),
          activityView(h),
          resourcesView(h, node, nodes.indexOf(node), stale, model.window),
          h.div.class("grid", "machine-details").children(
            ProfileList(h, node),
            noteView(h, node, model.noteDraft),
            tagsView(h, node, model.tagsDraft, isLocal)
          ),
          h.div.class("actions").children(
            h.button.attr("type", "button").class("button", "danger").on("click", MachinePageMessage.ClickedRevoke())
              .children("Revoke")
          ),
          updateDialog(h, node, model.confirmingUpdate),
          revokeDialog(h, node, model.confirmingRevoke, isLocal)
        )
      }
    })
  }
})

export const MachinePage = MachinePageNoDeps.pipe(
  Component.provide(
    Layer.mergeAll(
      ListNodes.layer,
      GetMetrics.layer,
      GetPlane.layer,
      ListAudit.layer,
      SaveNote.layer,
      SaveTags.layer,
      SetElevation.layer,
      UpdateNode.layer,
      RevokeNode.layer
    ).pipe(Layer.provide(FleetApi.layerHttp))
  )
)
