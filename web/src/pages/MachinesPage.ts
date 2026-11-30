import { Component, Head } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { Badge, failureMessage, platformOf, StatusDot, statusText } from "../components/view.ts"
import { type NodeStatus, runsAsRoot } from "../domain/Fleet.ts"
import { GetPlane } from "../queries/GetPlane.ts"
import { ListNodes } from "../queries/ListNodes.ts"
import { FleetApi } from "../services/FleetApi.ts"
import { AppRoute, machineUrl } from "../routes.ts"

export const MachinesPageNoDeps = Html.component({
  name: "MachinesPage",
  model: Schema.Struct({}),
  message: Schema.Never,
  queries: {
    nodes: { query: ListNodes, args: () => ({}) },
    plane: { query: GetPlane, args: () => ({}) }
  }
}).make({
  init: () => ({}),
  update: (model) => model,
  head: () => [Head.title("Machines")],
  view: (h) => {
    const localId = AsyncResult.isSuccess(h.queries.plane) ? h.queries.plane.value.local_node_id : undefined
    const row = (node: NodeStatus) => {
      const p = node.profile
      return h.tr.key(node.id).children(
        h.td(
          h.div.class("host-line").children(
            h.a.attr("href", machineUrl(node.id)).class("machine").children(
              StatusDot(h, node.online),
              h.span.class("host").children(node.hostname)
            ),
            h.span.class("status").children(
              statusText(node),
              node.id === localId && Badge(h, "neutral").children("this machine"),
              node.update_available === true && Badge(h, "warn").children("update available")
            )
          )
        ),
        h.td(
          h.div.class("platform").children(
            h.span(platformOf(node)),
            p?.arch !== undefined && p.os_version !== undefined && h.span.class("arch").children(p.arch)
          )
        ),
        h.td.attr("data-label", "Runs as").children(
          runsAsRoot(p)
            ? Badge(h, "danger").children(p?.run_as ?? "root")
            : (p?.run_as ?? "")
        ),
        h.td.attr("data-label", "Elevation").children(
          p?.elevation === undefined || p.elevation === ""
            ? h.span.class("muted").children("unavailable")
            : Badge(h, p.elevation === "always" ? "warn" : "neutral").children(p.elevation)
        ),
        h.td((node.tags ?? []).map((t) => h.span.key(t).class("tag").children(t)))
      )
    }
    const nodes = AsyncResult.isSuccess(h.queries.nodes) ? h.queries.nodes.value : []
    const online = nodes.filter((n) => n.online).length
    return h.div.class("page").children(
      h.header.class("page-head").children(
        h.div(
          h.h1("Machines"),
          nodes.length > 0 && h.p.class("lede").children(
            h.strong(`${online} of ${nodes.length}`),
            nodes.length === 1 ? " machine online" : " machines online"
          )
        ),
        h.a.attr("href", AppRoute.print(AppRoute.Add())).class("button", "primary").children("Add machine")
      ),
      AsyncResult.match(h.queries.nodes, {
        onInitial: () => h.p.class("muted").children("Loading machines…"),
        onFailure: ({ cause }) => h.p.class("error").attr("role", "alert").children(failureMessage(cause)),
        onSuccess: ({ value: nodes }) =>
          nodes.length === 0
            ? h.div.class("card", "empty").children(
              h.h2("No machines yet"),
              h.p("Add a machine with a one-line install command, or let the plane install it over SSH."),
              h.a.attr("href", AppRoute.print(AppRoute.Add())).class("button", "primary").children("Add machine")
            )
            : h.div.class("card", "flush").children(
              h.table.class("table", "roster").children(
                h.thead(h.tr(
                  h.th("Machine"),
                  h.th("Platform"),
                  h.th("Runs as"),
                  h.th("Elevation"),
                  h.th("Tags")
                )),
                h.tbody(nodes.map(row))
              )
            )
      })
    )
  }
})

export const MachinesPage = MachinesPageNoDeps.pipe(
  Component.provide(Layer.mergeAll(ListNodes.layer, GetPlane.layer).pipe(Layer.provide(FleetApi.layerHttp)))
)
