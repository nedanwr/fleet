import { Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { ago, Badge, failureMessage, formatTime, latest, StaleNotice } from "../../components/view.ts"
import type { AuditEntry } from "../../domain/Fleet.ts"
import { ListAudit, ListNodes } from "../../queries.ts"
import { machineUrl } from "../../routes.ts"
import { FleetApi } from "../../services/FleetApi.ts"

export const AuditPageMessage = UiSchema.TaggedEnum({
  ToggledEntry: { id: Schema.Number },
  PickedNode: { node: Schema.String }
})

const via = (v: string) => v === "local" ? "local agent" : v.replace(/^token:/, "remote: ")

const duration = (ms: number) => ms < 1000 ? `${ms} ms` : ms < 60_000 ? `${(ms / 1000).toFixed(1)} s` : `${Math.round(ms / 60_000)} min`

export const AuditPageNoDeps = Html.component({
  name: "AuditPage",
  model: Schema.Struct({ node: Schema.String, expanded: Schema.NullOr(Schema.Number) }),
  message: AuditPageMessage,
  queries: {
    audit: { query: ListAudit, args: ({ model }) => ({ node: model.node, limit: 200 }) },
    nodes: { query: ListNodes, args: () => ({}) }
  }
}).make({
  init: () => ({ node: "", expanded: null }),
  update: {
    ToggledEntry: ($, { id }) => $.evolve({ expanded: $.model.expanded === id ? null : id }),
    PickedNode: ($, { node }) => $.evolve({ node, expanded: null })
  },
  head: () => [Head.title("Audit log")],
  view: (h, model) => {
    const row = (e: AuditEntry) => {
      const result = e.error !== undefined
        ? Badge(h, "danger").children("error")
        : e.exit_code === undefined
        ? h.span.class("muted").children("—")
        : Badge(h, e.exit_code === 0 ? "good" : "danger").children(String(e.exit_code))
      const expanded = model.expanded === e.id
      const tool = e.tool.replace(/^fleet\./, "")
      const time = formatTime(e.at)
      return h.tr.key(String(e.id)).class(expanded && "expanded").children(
        h.td(
          e.node_id !== undefined && e.node_id !== ""
            ? h.a.attr("href", machineUrl(e.node_id)).children(e.hostname ?? e.node_id)
            : h.span.class("muted").children("—")
        ),
        h.td.class("cmd-cell").children(
          h.button.attr("type", "button").attr("aria-expanded", expanded ? "true" : "false")
            .attr("title", e.command || tool).on("click", AuditPageMessage.ToggledEntry({ id: e.id }))
            .children(h.code(e.command || tool)),
          expanded && h.time.class("mono", "muted").children(time),
          e.error !== undefined && h.div.class("error", "small").children(e.error)
        ),
        h.td(result),
        h.td.class("mono").attr("title", time).children(`${ago(e.at)} ago`),
        h.td.class("small").attr("data-label", "Tool").children(h.code(tool)),
        h.td.class("small").attr("data-label", "Account").children(
          e.identity ?? "—", e.elevated === true && Badge(h, "warn").children("elevated")
        ),
        h.td.class("small").attr("data-label", "Connection").children(via(e.via)),
        h.td.class("small").attr("data-label", "Duration").children(h.code(duration(e.duration_ms)))
      )
    }
    const nodes = latest(h.queries.nodes)
    return h.div.class("page").children(
      h.header.class("page-head").children(h.h1("Audit log")),
      StaleNotice(h, h.queries.audit),
      h.div.class("audit-tools").children(
        h.p.class("page-intro").children(
          "Every tool call agents make, with the node, the user it ran as, and whether it was elevated. Secret values never appear here."
        ),
        h.label.class("filter").children(
          h.span.class("muted").children("Machine"),
          h.select.on("change", ({ value }) => AuditPageMessage.PickedNode({ node: value })).children(
            h.option.attr("value", "").selected(model.node === "").children("All machines"),
            AsyncResult.isSuccess(nodes)
              ? nodes.value.map((n) =>
                h.option.key(n.id).attr("value", n.id).selected(model.node === n.id).children(n.hostname)
              )
              : []
          )
        )
      ),
      AsyncResult.match(latest(h.queries.audit), {
        onInitial: () => h.p.class("muted").children("Loading…"),
        onFailure: ({ cause }) => h.p.class("error").attr("role", "alert").children(failureMessage(cause)),
        onSuccess: ({ value: entries }) =>
          entries.length === 0
            ? h.div.class("empty").children(h.p("No tool calls recorded yet."))
            : h.table.class("table", "audit").children(
              h.thead(h.tr(
                h.th("Machine"), h.th("Command"), h.th("Exit"), h.th("Time"),
                h.th("Tool"), h.th("Account"), h.th("Connection"), h.th("Duration")
              )),
              h.tbody(entries.map(row))
            )
      })
    )
  }
})

export const AuditPage = AuditPageNoDeps.pipe(
  Component.provide(Layer.mergeAll(ListAudit.layer, ListNodes.layer).pipe(Layer.provide(FleetApi.layerHttp)))
)
