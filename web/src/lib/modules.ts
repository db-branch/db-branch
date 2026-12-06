// How modules and licence plans read in the console.

// Plans, as the server reads them (keys of the earlier plans arrive as
// the plan that replaced them).
// Every plan includes every paid module and any number of nodes; they differ
// in how many people use the paid modules.
const plans: Record<string, [string, string]> = {
  free: ["Free", "up to 5 people"],
  lite: ["Lite", "up to 20 people"],
  team: ["Team", "up to 20 people"],
  business: ["Business", "unlimited people"],
};

export function planLabel(plan?: string, maxUsers?: number): string {
  const p = plans[plan || "business"];
  if (!p) return plan ?? "";
  const limit = maxUsers && maxUsers > 0 ? `up to ${maxUsers} ${maxUsers === 1 ? "person" : "people"}` : p[1];
  return `${p[0]} · ${limit}`;
}

// moduleLabel is how a module reads in the sidebar and headings; the module name itself is unchanged.
const moduleLabels: Record<string, string> = { audit: "Audit", auth: "Auth", proxysql: "ProxySQL" };
export function moduleLabel(name: string): string {
  return moduleLabels[name] ?? name.charAt(0).toUpperCase() + name.slice(1);
}
