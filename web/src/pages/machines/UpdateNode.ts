import { Command, UiSchema } from "@effect/ui"
import type { Html } from "@effect/ui/html"
import { Effect, Schema } from "effect"
import { AuditTag, type NodeStatus, NodesTag } from "../../domain/Fleet.ts"
import { FleetApi } from "../../services/FleetApi.ts"

export const updateResults = {
  SucceededUpdateNode: { message: Schema.String },
  FailedUpdateNode: { reason: Schema.String }
}
const Result = UiSchema.TaggedEnum(updateResults)

export class UpdateNode extends Command.Service<UpdateNode>()("machines/UpdateNode", {
  args: { id: Schema.String },
  group: ["id"],
  success: Result,
  invalidates: () => [NodesTag, AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) =>
      api.updateNode(id).pipe(Effect.match({
        onSuccess: (res) =>
          Result.SucceededUpdateNode({
            message: res.restarting
              ? `Updated from ${res.from} to ${res.to ?? "the plane's build"}; the node is back online.`
              : res.to !== undefined && res.to !== res.from
              ? `Runs ${res.from}, newer than ${res.to} that the plane hands out; left as it is.`
              : `Already on ${res.from}.`
          }),
        onFailure: (e) => Result.FailedUpdateNode({ reason: e.message })
      }))
  }))
}

export const updateLabel = (node: NodeStatus) => `Update ${node.hostname} to ${node.update_target ?? "the plane’s build"}`

export const updateDialog = <M>(h: Html.H<M>, node: NodeStatus, open: boolean, cancel: M, confirm: M) =>
  h.dialog.class("dialog", "update-dialog").attr("aria-label", updateLabel(node)).modal(open)
    .on("cancel", cancel)
    .on("close", cancel)
    .children(
      h.h2(`${updateLabel(node)}?`),
      h.p("The supervisor checks the release, installs it and restarts the node. The node reconnects automatically."),
      h.div.class("actions").children(
        h.button.attr("type", "button").class("button").on("click", cancel)
          .children("Cancel"),
        h.button.attr("type", "button").class("button", "primary").disabled(!node.online || h.isRunning(UpdateNode, { id: node.id }))
          .on("click", confirm).children("Update")
      )
    )
