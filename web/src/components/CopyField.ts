import { Command, Component, Subscription, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Context, Effect, Layer, Schema, Stream } from "effect"

export const CopyFieldMessage = UiSchema.TaggedEnum({
  ClickedCopy: {},
  SucceededCopyText: {},
  FailedCopyText: {},
  Expired: {}
})

// The browser's clipboard, behind a service so the Command can be faked.
export class Clipboard extends Context.Service<Clipboard, {
  write(text: string): Effect.Effect<void, Error>
}>()("fleet/Clipboard") {
  static readonly layerBrowser = Layer.succeed(Clipboard, Clipboard.of({
    write: (text) =>
      Effect.tryPromise({
        try: () => navigator.clipboard.writeText(text),
        catch: (cause) => new Error(String(cause))
      })
  }))
}

export class CopyText extends Command.Service<CopyText>()("fleet/CopyText", {
  args: { text: Schema.String },
  success: CopyFieldMessage
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const clipboard = yield* Clipboard
    return ({ text }) =>
      clipboard.write(text).pipe(
        Effect.match({
          onSuccess: () => CopyFieldMessage.SucceededCopyText(),
          onFailure: () => CopyFieldMessage.FailedCopyText()
        })
      )
  }))
}

// A command or snippet to paste somewhere, with a Copy button.
export const CopyFieldNoDeps = Html.component({
  name: "CopyField",
  props: Schema.Struct({ text: Schema.String, label: Schema.String }),
  model: Schema.Struct({ status: Schema.Literals(["idle", "copied", "failed"]) }),
  message: CopyFieldMessage
}).make({
  init: () => ({ status: "idle" as const }),
  update: {
    ClickedCopy: ($) => $.run(CopyText.make({ text: $.props.text })),
    SucceededCopyText: ($) => $.evolve({ status: "copied" }),
    FailedCopyText: ($) => $.evolve({ status: "failed" }),
    Expired: ($) => $.evolve({ status: "idle" })
  },
  subscriptions: ({ model }) => [
    model.status !== "idle" &&
    Subscription.make("expire", model.status, () =>
      Stream.fromEffect(Effect.as(Effect.sleep("2 seconds"), CopyFieldMessage.Expired())))
  ],
  view: (h, model) =>
    h.div.class("copy").children(
      h.pre.attr("aria-label", h.props.label).attr("tabindex", "0").children(h.code(h.props.text)),
      h.button.attr("type", "button").class("button", "small").on("click", CopyFieldMessage.ClickedCopy())
        .children(model.status === "copied" ? "Copied" : model.status === "failed" ? "Select and copy" : "Copy")
    )
})

export const CopyField = CopyFieldNoDeps.pipe(
  Component.provide(CopyText.layer.pipe(Layer.provide(Clipboard.layerBrowser)))
)
