// Keep the final directory and filename for long absolute paths. Do not infer
// the server's HOME from the browser or assume a particular user's layout.
export function displayMeshPath(path?: string): string {
  if (!path) return "-";
  if (!path.startsWith("/")) return path;
  const parts = path.split("/").filter(Boolean);
  return parts.length > 2 ? `…/${parts.slice(-2).join("/")}` : path;
}
