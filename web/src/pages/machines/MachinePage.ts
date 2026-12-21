import { Command, Component, Head, Router, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { RadioGroup } from "@effect/ui-kit"
import { Effect, Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { ago, Badge, failureMessage, formatTime, latest, staleData, StaleNotice, MachineTile, PlaneHostTag, StatusDot, statusText } from "../../components/view.ts"
import { AuditTag, type NodeStatus, NodesTag, type Profile, runsAsRoot } from "../../domain/Fleet.ts"
import { GetPlane, ListAudit, ListNodes } from "../../queries.ts"
import { AppRoute } from "../../routes.ts"
import { FleetApi } from "../../services/FleetApi.ts"

export const MachinePageMessage = UiSchema.TaggedEnum({
  UpdatedNote: { note: Schema.String },
  ClickedSaveNote: {},
  ClickedDiscardNote: {},
  SucceededSaveNote: {},
  FailedSaveNote: { reason: Schema.String },
  UpdatedTags: { tags: Schema.String },
  SubmittedTags: {},
  SucceededSaveTags: {},
  FailedSaveTags: { reason: Schema.String },
  PickedElevation: { value: Schema.String },
  SucceededSetElevation: { elevation: Schema.String },
  FailedSetElevation: { reason: Schema.String },
  ClickedUpdate: {},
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

const elevationItems = [
  { value: "always", label: "Always", help: "Elevated commands run without asking." },
  { value: "approve", label: "Approve each", help: "Each one waits until an admin on the machine approves it." },
  { value: "off", label: "Off", help: "Elevated commands are refused." }
]

// Tags as typed: "web, prod db" is ["web", "prod", "db"].
const parseTags = (text: string): ReadonlyArray<string> =>
  text.split(/[\s,]+/).map((t) => t.trim().toLowerCase()).filter((t) => t !== "" && t !== "plane")

const MachinePageDef = Html.component({
  name: "MachinePage",
  props: Schema.Struct({ id: Schema.String }),
  model: Schema.Struct({
    // null while the user hasn't edited, so the saved value shows.
    noteDraft: Schema.NullOr(Schema.String),
    tagsDraft: Schema.NullOr(Schema.String),
    confirmingRevoke: Schema.Boolean,
    notice: Schema.NullOr(Schema.String),
    error: Schema.NullOr(Schema.String)
  }),
  message: MachinePageMessage,
  queries: {
    nodes: { query: ListNodes, args: () => ({}) },
    plane: { query: GetPlane, args: () => ({}) },
    audit: { query: ListAudit, args: ({ props }) => ({ node: props.id, limit: 15 }) }
  }
})

const nodeOf = (nodes: AsyncResult.AsyncResult<ReadonlyArray<NodeStatus>, unknown>, id: string) =>
  AsyncResult.isSuccess(nodes) ? nodes.value.find((n) => n.id === id) : undefined

const ProfileList = MachinePageDef.fragment((h, node: NodeStatus) => {
  const p: Profile = node.profile ?? {}
  const row = (label: string, value: string | undefined) =>
    value !== undefined && value !== "" && h.div.key(label).children(h.dt(label), h.dd.class("mono").children(value))
  const toolchains = Object.entries(p.toolchains ?? {}).sort(([a], [b]) => a.localeCompare(b))
  return h.dl.class("facts").children(
    row("System", p.os_version ?? p.os),
    row("Architecture", p.arch),
    row("Kernel", p.kernel),
    row("CPUs", p.cpus?.toString()),
    row("Shell", p.shell),
    row("Workspace", p.workspace),
    row("Node version", p.software),
    row("Tailscale device", node.tailscale_id),
    row("Key", node.key_fingerprint),
    row("Paired", formatTime(node.paired_at)),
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
  )
})

const ElevationCard = MachinePageDef.fragment((h, node: NodeStatus) => {
  const p = node.profile ?? {}
  const supervised = p.elevation !== undefined && p.elevation !== ""
  const locked = p.elevation_locked === true
  const disabled = !supervised || locked || !node.online || h.isRunning(SetElevation)
  return h.section.children(
    h.h2("Elevation"),
    h.p.class("muted").children(
      "Agents run admin commands with ",
      h.code("elevate: true"),
      " or ",
      h.code("sudo"),
      ". The node's supervisor runs them as root without a password, per this setting."
    ),
    !supervised
      ? h.p.class("notice").children(
        "This node runs without a supervisor, so it cannot run elevated commands."
      )
      : RadioGroup(h, {
        props: {
          value: p.elevation ?? null,
          items: elevationItems.map(({ value }) => ({ value })),
          name: "elevation",
          disabled
        },
        onEmit: { Picked: ({ value }) => MachinePageMessage.PickedElevation({ value }) },
        view: (radioGroup) =>
          radioGroup.root(h.div.class("choices").attr("aria-label", "Elevation")).children(
            elevationItems.map(({ help, label, value }) =>
              h.label.key(value).class("choice").children(
                radioGroup.radio({ element: h.button.class("radio"), value }).children(
                  radioGroup.indicator({ element: h.span.class("radio-dot"), value })
                ),
                h.span(h.strong(label), h.span.class("muted").children(help))
              )
            )
          )
      }),
    locked && h.p.class("notice").children(
      "Locked by an admin on this machine. Change it there with ",
      h.code("fleet node config --elevation <setting>"),
      "."
    ),
    supervised && !locked && !node.online && h.p.class("muted").children("The machine must be online to change this.")
  )
})

const SoftwareCard = MachinePageDef.fragment((h, node: NodeStatus, planeVersion: string | undefined) => {
  const p = node.profile ?? {}
  const busy = h.isRunning(UpdateNode)
  return h.section.children(
    h.h2("Node software"),
    h.p.class("muted").children(
      "Runs ",
      h.strong(p.software ?? "an unknown version"),
      planeVersion !== undefined ? `; the plane runs ${planeVersion}.` : "."
    ),
    node.newer_than_plane === true && h.p.class("muted").children(
      "Newer than the plane: node releases can ship without a plane update."
    ),
    node.update_available === true
      ? h.div.class("stack").children(
        h.p.class("muted").children(
          "Updating sends the node release the plane hands out",
          node.update_target !== undefined ? ` (${node.update_target})` : "",
          " to the machine. Its supervisor checks the release signature ",
          "(or that elevation is set to always) before installing it and restarting."
        ),
        h.div.class("actions").children(
          h.button.attr("type", "button").class("button", "primary").disabled(!node.online || busy)
            .on("click", MachinePageMessage.ClickedUpdate())
            .children(
              busy ? "Updating…" : node.update_target !== undefined ? `Update to ${node.update_target}` : "Update node"
            )
        ),
        !node.online && h.p.class("muted").children("The machine must be online to update.")
      )
      : h.p.class("muted").children(
        node.update_target !== undefined
          ? `Up to date: the plane hands out ${node.update_target}.`
          : "Up to date with the plane."
      )
  )
})

const noteView = MachinePageDef.fragment((h, node: NodeStatus, draft: string | null) => {
  const saved = node.note ?? ""
  const value = draft ?? saved
  const dirty = draft !== null && draft !== saved
  return h.section.children(
    h.h2("FLEET.md"),
    h.p.class("muted").children(
      "A note agents read before they act on this machine, such as \"build box; never touch /data\"."
    ),
    h.textarea.class("note").attrs({ "aria-label": "FLEET.md", rows: "8", spellcheck: "false" })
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
    h.h2("Recent agent activity"),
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
              h.span.class("cmd-wrap").children(
                h.code.class("cmd").attr("title", e.command ?? "").children(e.command ?? ""),
                e.elevated === true && Badge(h, "warn").children("elevated")
              ),
              e.error !== undefined
                ? Badge(h, "danger").children("error")
                : e.exit_code !== undefined && e.exit_code !== 0
                ? Badge(h, "danger").children(`exit ${e.exit_code}`)
                : h.span()
            )
          ))
    }),
    h.a.attr("href", AppRoute.print(AppRoute.Audit())).children("Full audit log")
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
  init: () => ({ noteDraft: null, tagsDraft: null, confirmingRevoke: false, notice: null, error: null }),
  update: {
    UpdatedNote: ($, { note }) => $.evolve({ noteDraft: note }),
    ClickedSaveNote: ($) =>
      $.model.noteDraft === null
        ? $.model
        : $.evolve({ error: null, notice: null }).run(SaveNote.make({ id: $.props.id, note: $.model.noteDraft })),
    ClickedDiscardNote: ($) => $.evolve({ noteDraft: null }),
    SucceededSaveNote: ($) => $.evolve({ noteDraft: null, notice: "FLEET.md saved." }),
    FailedSaveNote: ($, { reason }) => $.evolve({ error: reason }),
    UpdatedTags: ($, { tags }) => $.evolve({ tagsDraft: tags }),
    SubmittedTags: ($) =>
      $.model.tagsDraft === null
        ? $.model
        : $.evolve({ error: null, notice: null })
          .run(SaveTags.make({ id: $.props.id, tags: parseTags($.model.tagsDraft) })),
    SucceededSaveTags: ($) => $.evolve({ tagsDraft: null, notice: "Tags saved." }),
    FailedSaveTags: ($, { reason }) => $.evolve({ error: reason }),
    PickedElevation: ($, { value }) =>
      $.evolve({ error: null, notice: null }).run(SetElevation.make({ id: $.props.id, elevation: value })),
    SucceededSetElevation: ($, { elevation }) => $.evolve({ notice: `Elevation set to ${elevation}.` }),
    FailedSetElevation: ($, { reason }) => $.evolve({ error: reason }),
    ClickedUpdate: ($) => $.evolve({ error: null, notice: null }).run(UpdateNode.make({ id: $.props.id })),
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
                p.os_version !== undefined && h.span(p.os_version),
                h.span.class("mono").attr("title", "Node ID").children(node.id)
              )
            ),
            h.div.class("actions").children(
              h.button.attr("type", "button").class("button", "danger").on("click", MachinePageMessage.ClickedRevoke())
                .children("Revoke")
            )
          ),
          StaleNotice(h, h.queries.nodes),
          runsAsRoot(p) && h.div.class("banner", "danger").attr("role", "alert").children(
            h.strong(`Agent commands run as ${p.run_as ?? "root"}.`),
            " There is no privilege separation on this machine. Reinstall it with a dedicated user unless you really need this."
          ),
          model.notice !== null && h.p.class("banner", "good").attr("role", "status").children(model.notice),
          model.error !== null && h.p.class("banner", "danger").attr("role", "alert").children(model.error),
          h.div.class("grid").children(
            h.div.class("stack").children(
              noteView(h, node, model.noteDraft),
              ElevationCard(h, node),
              tagsView(h, node, model.tagsDraft, isLocal)
            ),
            h.div.class("stack").children(
              h.section.children(
                h.h2("Profile"),
                h.p.class("muted").children(
                  "Agent work runs as ",
                  h.strong(p.run_as ?? "unknown"),
                  p.shell !== undefined ? ` in ${p.shell}` : "",
                  "."
                ),
                ProfileList(h, node)
              ),
              !isLocal && SoftwareCard(h, node, planeVersion),
              activityView(h)
            )
          ),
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
