import { Query } from "@effect/ui"
import { Effect, Schema } from "effect"
import { ApiError, McpToken, McpTokensTag } from "../domain/Fleet.ts"
import { FleetApi } from "../services/FleetApi.ts"

export class ListMcpTokens extends Query.Service<ListMcpTokens>()("fleet/ListMcpTokens", {
  success: Schema.Array(McpToken),
  error: ApiError,
  staleTime: "10 seconds",
  tags: [McpTokensTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.mcpTokens
  }))
}
