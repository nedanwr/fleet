import { Query } from "@effect/ui"
import { Effect, Schema } from "effect"
import { ApiError, AuditEntry, AuditTag } from "../domain/Fleet.ts"
import { FleetApi } from "../services/FleetApi.ts"

// The newest entries first; node "" means every node.
export class ListAudit extends Query.Service<ListAudit>()("fleet/ListAudit", {
  args: { node: Schema.String, limit: Schema.Number },
  success: Schema.Array(AuditEntry),
  error: ApiError,
  staleTime: "2 seconds",
  refetchInterval: "5 seconds",
  tags: [AuditTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ limit, node }) => api.audit(node, limit)
  }))
}
