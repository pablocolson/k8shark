interface Locatable {
  name?: string;
  namespace?: string;
  ip: string;
}

export function iflString(value: string): string {
  return `"${value.replace(/(["\\])/g, "\\$1")}"`;
}

export function endpointSideClause(side: "src" | "dst", ep: Locatable): string {
  const identity = ep.name ? `${side}.name == ${iflString(ep.name)}` : `${side}.ip == ${iflString(ep.ip)}`;
  return ep.namespace ? `${identity} and ${side}.namespace == ${iflString(ep.namespace)}` : identity;
}

export function endpointClause(ep: Locatable): string {
  const src = endpointSideClause("src", ep);
  const dst = endpointSideClause("dst", ep);
  return ep.namespace ? `(${dst}) or (${src})` : `${dst} or ${src}`;
}

export function conversationClause(src: Locatable, dst: Locatable): string {
  return `${endpointSideClause("src", src)} and ${endpointSideClause("dst", dst)}`;
}

// groupClause pivots the Top view's aggregated rows back to matching traffic,
// keyed on the group-by field. A namespace key is a plain name; a workload key
// is the hub's "namespace/workload" node label (see nodeLabel in graph.go), so
// it splits into a namespace-scoped workload match on either endpoint. When a
// workload key has no namespace prefix (the label fell back to a bare
// name/IP), it matches the workload field alone.
export function groupClause(groupBy: "workload" | "namespace", key: string): string {
  if (groupBy === "namespace") {
    return `src.namespace == "${key}" or dst.namespace == "${key}"`;
  }
  const slash = key.indexOf("/");
  if (slash < 0) {
    return `src.workload == "${key}" or dst.workload == "${key}"`;
  }
  const ns = key.slice(0, slash);
  const wl = key.slice(slash + 1);
  return (
    `(src.namespace == "${ns}" and src.workload == "${wl}") or ` +
    `(dst.namespace == "${ns}" and dst.workload == "${wl}")`
  );
}
