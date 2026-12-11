import { Query } from "@effect/ui"
import { Effect } from "effect"
import { ApiError, PlaneInfo, PlaneTag } from "../domain/Fleet.ts"
import { FleetApi } from "../services/FleetApi.ts"

export class GetPlane extends Query.Service<GetPlane>()("fleet/GetPlane", {
  success: PlaneInfo,
  error: ApiError,
  staleTime: "1 minute",
  tags: [PlaneTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.plane
  }))
}
