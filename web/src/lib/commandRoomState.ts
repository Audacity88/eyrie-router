export const commandRoomMeshEmptyText = "No agent mesh configured. Set command_room.mesh_dir (or EYRIE_DEVELOPMENT_MESH_DIR) to show development work here.";

interface DevelopmentMeshContent {
  assignments?: unknown[] | null;
  work_items?: unknown[] | null;
  runtime_smokes?: unknown[] | null;
  project_controls?: unknown[] | null;
}

export function isDevelopmentMeshEmpty(mesh?: DevelopmentMeshContent | null): boolean {
  return !mesh || [mesh.assignments, mesh.work_items, mesh.runtime_smokes, mesh.project_controls]
    .every((items) => !items?.length);
}
