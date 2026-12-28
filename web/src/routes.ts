import { Route } from "@effect/ui"
import { Schema } from "effect"

export const AppRoute = Route.union({
  Machines: Route.make("/"),
  Machine: Route.make("/machines/:id", { params: { id: Schema.String } }),
  Add: Route.make("/add"),
  Storage: Route.make("/storage"),
  Audit: Route.make("/audit"),
  Connect: Route.make("/connect"),
  Plane: Route.make("/plane"),
  NotFound: Route.make("/*")
})
export type AppRoute = typeof AppRoute.Type

export const machineUrl = (id: string) => AppRoute.print(AppRoute.Machine({ params: { id } }))
