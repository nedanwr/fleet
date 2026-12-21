import { Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { Badge, failureMessage, formatTime, Live } from "../../components/view.ts"
import type { AuditEntry } from "../../domain/Fleet.ts"
import { ListAudit, ListNodes } from "../../queries.ts"
import { machineUrl } from "../../routes.ts"
import { FleetApi } from "../../services/FleetApi.ts"

export const AuditPageMessage = UiSchema.TaggedEnum({
  PickedNode: { node: Schema.String }
})

const via = (v: string) => v === "local" ? "local agent" : v.replace(/^token:/, "remote: ")

const duration = (ms: number) => ms < 1000 ? `${ms} ms` : ms < 60_000 ? `${(ms / 1000).toFixed(1)} s` : `${Math.round(ms / 60_000)} min`

export const AuditPageNoDeps = Html.component({
  name: "AuditPage",
  model: Schema.Struct({ node: Schema.String }),
  message: AuditPageMessage,
  queries: {
    audit: { query: ListAudit, args: ({ model }) => ({ node: model.node, limit: 200 }) },
    nodes: { query: ListNodes, args: () => ({}) }
  }
}).make({
  init: () => ({ node: "" }),
  update: {
    PickedNode: ($, { node }) => $.evolve({ node })
  },
  head: () => [Head.title("Audit log")],
  view: (h, model) => {
    const row = (e: AuditEntry) => {
      const result = e.error !== undefined
        ? Badge(h, "danger").children("error")
        : e.exit_code === undefined
        ? h.span.class("muted").children("—")
        : Badge(h, e.exit_code === 0 ? "good" : "danger").children(String(e.exit_code))
      return h.tr.key(String(e.id)).children(
        h.td.class("nowrap", "mono").children(formatTime(e.at)),
        h.td.class("small", "nowrap").children(via(e.via)),
        h.td.class("mono", "tool").children(e.tool.replace(/^fleet\./, "")),
        h.td.class("nowrap").children(
          e.node_id !== undefined && e.node_id !== ""
            ? h.a.attr("href", machineUrl(e.node_id)).children(e.hostname ?? e.node_id)
            : h.span.class("muted").children("—")
        ),
        h.td.class("small", "identity").children(e.identity ?? "", e.elevated === true && Badge(h, "warn").children("elevated")),
        h.td(result),
        h.td.class("nowrap", "mono").children(duration(e.duration_ms)),
        h.td.class("cmd-cell").children(
          h.code.attr("title", e.command ?? "").children(e.command ?? ""),
          e.error !== undefined && h.div.class("error", "small").children(e.error)
        )
      )
    }
    return h.div.class("page").children(
      h.header.class("page-head").children(
        h.h1("Audit log"),
        AsyncResult.isSuccess(h.queries.audit) && Live(h)
      ),
      h.div.class("audit-tools").children(
        h.p.class("page-intro").children(
          "Every tool call agents make, with the node, the user it ran as, and whether it was elevated. Secret values never appear here."
        ),
        h.label.class("filter").children(
          h.span.class("muted").children("Machine"),
          h.select.on("change", ({ value }) => AuditPageMessage.PickedNode({ node: value })).children(
            h.option.attr("value", "").selected(model.node === "").children("All machines"),
            AsyncResult.isSuccess(h.queries.nodes)
              ? h.queries.nodes.value.map((n) =>
                h.option.key(n.id).attr("value", n.id).selected(model.node === n.id).children(n.hostname)
              )
              : []
          )
        )
      ),
      AsyncResult.match(h.queries.audit, {
        onInitial: () => h.p.class("muted").children("Loading…"),
        onFailure: ({ cause }) => h.p.class("error").attr("role", "alert").children(failureMessage(cause)),
        onSuccess: ({ value: entries }) =>
          entries.length === 0
            ? h.div.class("empty").children(h.p("No tool calls recorded yet."))
            : h.div.class("scroll").children(
              h.table.class("table").children(
                h.thead(h.tr(
                  h.th("Time"),
                  h.th("Via"),
                  h.th("Tool"),
                  h.th("Machine"),
                  h.th("As"),
                  h.th("Exit"),
                  h.th("Took"),
                  h.th("Command")
                )),
                h.tbody(entries.map(row))
              )
            )
      })
    )
  }
})

export const AuditPage = AuditPageNoDeps.pipe(
  Component.provide(Layer.mergeAll(ListAudit.layer, ListNodes.layer).pipe(Layer.provide(FleetApi.layerHttp)))
)
