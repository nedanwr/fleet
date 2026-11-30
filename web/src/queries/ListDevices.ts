import { Query } from "@effect/ui"
import { Effect, Schema } from "effect"
import { ApiError, Device, NodesTag } from "../domain/Fleet.ts"
import { FleetApi } from "../services/FleetApi.ts"

export class ListDevices extends Query.Service<ListDevices>()("fleet/ListDevices", {
  success: Schema.Array(Device),
  error: ApiError,
  staleTime: "10 seconds",
  tags: [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.devices
  }))
}
