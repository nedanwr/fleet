import { Query } from "@effect/ui"
import { Effect, Schema } from "effect"
import { ApiError, NodeStatus, NodesTag } from "../domain/Fleet.ts"
import { FleetApi } from "../services/FleetApi.ts"

// Polled, so machines going on- and offline show without a reload.
export class ListNodes extends Query.Service<ListNodes>()("fleet/ListNodes", {
  success: Schema.Array(NodeStatus),
  error: ApiError,
  staleTime: "2 seconds",
  refetchInterval: "3 seconds",
  tags: [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.nodes
  }))
}
