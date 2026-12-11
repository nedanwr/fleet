import { Command, Component, Head, Router, UiSchema } from "@effect/ui"
import { Html, HtmlHead } from "@effect/ui/html"
import { Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { AddMachinePage } from "./pages/add/AddMachinePage.ts"
import { AuditPage } from "./pages/audit/AuditPage.ts"
import { ConnectPage } from "./pages/connect/ConnectPage.ts"
import { MachinePage } from "./pages/machines/MachinePage.ts"
import { MachinesPage } from "./pages/MachinesPage.ts"
import { PlanePage } from "./pages/plane/PlanePage.ts"
import { GetPlane } from "./queries/GetPlane.ts"
import { GetPlaneUpdate } from "./queries/GetPlaneUpdate.ts"
import { AppRoute } from "./routes.ts"
import { FleetApi } from "./services/FleetApi.ts"

export const AppMessage = UiSchema.TaggedEnum({
  ChangedRoute: { route: AppRoute },
  ClickedBackToMachines: {}
})

type Section = "machines" | "add" | "audit" | "connect" | "plane" | null

const sectionOf = (route: AppRoute): Section =>
  AppRoute.match(route, {
    Machines: () => "machines" as const,
    Machine: () => "machines" as const,
    Add: () => "add" as const,
    Audit: () => "audit" as const,
    Connect: () => "connect" as const,
    Plane: () => "plane" as const,
    NotFound: () => null
  })

const nav: ReadonlyArray<{ section: Section; label: string; href: string }> = [
  { section: "machines", label: "Machines", href: AppRoute.print(AppRoute.Machines()) },
  { section: "add", label: "Add machine", href: AppRoute.print(AppRoute.Add()) },
  { section: "audit", label: "Audit log", href: AppRoute.print(AppRoute.Audit()) },
  { section: "connect", label: "Connect agent", href: AppRoute.print(AppRoute.Connect()) },
  { section: "plane", label: "Plane", href: AppRoute.print(AppRoute.Plane()) }
]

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
    const current = sectionOf(route)
    const plane = AsyncResult.isSuccess(h.queries.plane) ? h.queries.plane.value : undefined
    const updateAvailable = AsyncResult.isSuccess(h.queries.update) && h.queries.update.value.available
    return h.div.class("shell").children(
      h.nav.class("sidebar").attr("aria-label", "Main").children(
        h.a.attr("href", AppRoute.print(AppRoute.Machines())).class("brand").children(
          "Fleet",
          h.span.class("brand-mark").attr("aria-hidden", "true")
        ),
        h.ul(nav.map((item) =>
          h.li.key(item.label).children(
            h.a.attr("href", item.href).class("nav-link", item.section === current && "active")
              .attr("aria-current", item.section === current ? "page" : "false").children(item.label)
          )
        )),
        h.div.class("plane-info").children(
          AsyncResult.isFailure(h.queries.plane)
            ? h.span.class("error").children("Plane unreachable")
            : plane === undefined
            ? null
            : [
              h.span.class("plane-host").children(plane.url?.replace(/^https?:\/\//, "") ?? plane.id),
              h.span(`Plane ${plane.version}`),
              updateAvailable && current !== "plane" &&
              h.a.attr("href", AppRoute.print(AppRoute.Plane())).children("Update available")
            ]
        )
      ),
      h.main.class("content").children(
        AppRoute.match(route, {
          Machines: (r) => MachinesPage(h, { key: AppRoute.printPath(r) }),
          Machine: (r) => MachinePage(h, { key: AppRoute.printPath(r), props: { id: r.params.id } }),
          Add: (r) => AddMachinePage(h, { key: AppRoute.printPath(r) }),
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
