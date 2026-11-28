import { Html } from "@effect/ui/html"
import { Schema } from "effect"

// Placeholder root. The dashboard (machines, profiles, FLEET.md editor,
// audit log, agent connect page) arrives in Phase 5.
export const App = Html.component({
  name: "App",
  model: Schema.Struct({}),
  message: Schema.Never
}).make({
  init: () => ({}),
  update: (model) => model,
  view: (h) =>
    h.main.children(
      h.h1("Fleet"),
      h.p("Control plane dashboard: not built yet.")
    )
})
