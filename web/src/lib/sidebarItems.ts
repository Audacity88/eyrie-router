export const modelPickerItem = { path: "/picker", label: "model picker" } as const;

export function sidebarItemActive(pathname: string, path: string): boolean {
  return pathname === path || pathname.startsWith(`${path}/`);
}
