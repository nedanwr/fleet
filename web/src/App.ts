import { Command, Component, Head, Router, UiSchema } from "@effect/ui"
import { Html, HtmlHead } from "@effect/ui/html"
import { Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { downloadIcon, Icon } from "./components/view.ts"
import { AddMachinePage } from "./pages/add/AddMachinePage.ts"
import { AuditPage } from "./pages/audit/AuditPage.ts"
import { ConnectPage } from "./pages/connect/ConnectPage.ts"
import { MachinePage } from "./pages/machines/MachinePage.ts"
import { MachinesPage } from "./pages/MachinesPage.ts"
import { StoragePage } from "./pages/StoragePage.ts"
import { PlanePage } from "./pages/plane/PlanePage.ts"
import { GetPlane, GetPlaneUpdate } from "./queries.ts"
import { AppRoute } from "./routes.ts"
import { FleetApi } from "./services/FleetApi.ts"

export const AppMessage = UiSchema.TaggedEnum({
  ChangedRoute: { route: AppRoute },
  ClickedBackToMachines: {}
})

const nav = [
  ["Machines", AppRoute.Machines(), "M3 4h18v13H3zM12 17v3m-4 0h8"],
  ["Storage", AppRoute.Storage(), "M3 6a9 3 0 1 0 18 0 9 3 0 1 0-18 0v12a9 3 0 0 0 18 0V6M3 12a9 3 0 0 0 18 0"],
  ["Audit log", AppRoute.Audit(), "M2 12h5l3-8 4 16 3-8h5"],
  ["Plane", AppRoute.Plane(), "M3 4h18v6H3zM3 14h18v6H3zM7 7h1m-1 10h1"]
] as const

export const AppNoDeps = Html.component({
  name: "App",
  props: Schema.Struct({ route: AppRoute }),
  model: Schema.Struct({ route: AppRoute }),
  message: AppMessage,
  queries: {
    plane: { query: GetPlane, args: () => ({}) },
    update: { query: GetPlaneUpdate, args: () => ({}) }
  }
}).make({
  init: ($) => ({ route: $.props.route }),
  update: {
    ChangedRoute: ($, { route }) => $.evolve({ route }),
    ClickedBackToMachines: ($) => $.run(Router.push(AppRoute, AppRoute.Machines()).pipe(Command.asNoop))
  },
  subscriptions: ({ model }) => [
    Router.subscription(AppRoute, model.route, (route) => AppMessage.ChangedRoute({ route }))
  ],
  head: () => [Head.titleTemplate((title) => `${title} · Fleet`), HtmlHead.lang("en")],
  view: (h, { route }) => {
    const current = route._tag === "Machine" ? "Machines" : route._tag === "Connect" ? "Plane" : route._tag
    const plane = AsyncResult.isSuccess(h.queries.plane) ? h.queries.plane.value : undefined
    const updateAvailable = AsyncResult.isSuccess(h.queries.update) && h.queries.update.value.available
    return h.div.children(
      h.header.children(
        h.nav.attr("aria-label", "Main").children(
          h.a.attr("href", AppRoute.print(AppRoute.Machines())).class("brand").children(
            Icon(h, "M3 19 12 4l9 15-9-5zM12 4v10"), "Fleet"
          ),
          h.ul(nav.map(([label, target, icon]) => {
            const update = target._tag === "Plane" && updateAvailable
            const title = update ? "Plane update available" : label
            return h.li.key(target._tag).children(
              h.a.attr("href", AppRoute.print(target)).attr("aria-current", target._tag === current ? "page" : "false")
                .attr("aria-label", title).class(update ? "tip" : "").children(
                  Icon(h, update ? downloadIcon : icon), h.span(label), h.b(target._tag),
                  update && h.span.class("tip-text").attr("aria-hidden", "true").children(title)
                )
            )
          })),
          AsyncResult.isFailure(h.queries.plane)
            ? h.span.class("badge", "error").children("Plane unreachable")
            : plane && h.div.class("plane-host").children(
              h.span(plane.url?.replace(/^https?:\/\//, "") ?? plane.id),
              h.code.class("muted").children(plane.version)
            )
        )
      ),
      h.main.children(
        AppRoute.match(route, {
          Machines: (r) => MachinesPage(h, { key: AppRoute.printPath(r) }),
          Machine: (r) => MachinePage(h, { key: AppRoute.printPath(r), props: { id: r.params.id } }),
          Add: (r) => AddMachinePage(h, { key: AppRoute.printPath(r) }),
          Storage: (r) => StoragePage(h, { key: AppRoute.printPath(r) }),
          Audit: (r) => AuditPage(h, { key: AppRoute.printPath(r) }),
          Connect: (r) => ConnectPage(h, { key: AppRoute.printPath(r) }),
          Plane: (r) => PlanePage(h, { key: AppRoute.printPath(r) }),
          NotFound: () =>
            h.div.class("page").children(
              h.h1("Page not found"),
              h.button.attr("type", "button").class("button").on("click", AppMessage.ClickedBackToMachines())
                .children("Back to machines")
            )
        })
      )
    )
  }
})

export const App = AppNoDeps.pipe(
  Component.provide(Layer.mergeAll(GetPlane.layer, GetPlaneUpdate.layer).pipe(Layer.provide(FleetApi.layerHttp)))
)
