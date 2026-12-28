import { Router } from "@effect/ui"
import { BrowserHost, BrowserRouter } from "@effect/ui/html"
import { Effect, Layer } from "effect"
import { FetchHttpClient } from "effect/http"
import { App } from "./App.ts"
import { AppRoute } from "./routes.ts"
import "@fontsource-variable/geist"
import "@fontsource-variable/geist-mono"
import "./styles.css"

const Main = BrowserHost.mount(App, Router.props(AppRoute), document.getElementById("app")!).pipe(
  Layer.provide([BrowserRouter.layer({ routes: AppRoute }), FetchHttpClient.layer])
)

Layer.launch(Main).pipe(Effect.runFork)

// Escape dismisses a tooltip without moving focus or the pointer.
document.addEventListener("keydown", ({ key }) => {
  if (key !== "Escape") return
  for (const tip of document.querySelectorAll(".tip:is(:hover, :focus-visible):not([data-dismissed])")) {
    tip.setAttribute("data-dismissed", "")
    tip.addEventListener(tip.matches(":hover") ? "mouseleave" : "blur", () => tip.removeAttribute("data-dismissed"), { once: true })
  }
})
