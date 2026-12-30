import { basename, join } from "node:path";
import { shouldSkipDir } from "./exclude.ts";
import { unknownRuntimeFacts } from "./runtime.ts";
import type { ProjectsResponse } from "./server.ts";

type Fields = Record<string, unknown>;
const object = (v: unknown): Fields =>
  v && typeof v === "object" && !Array.isArray(v) ? v as Fields : {};
const list = (v: unknown): unknown[] => Array.isArray(v) ? v : [];
const text = (v: unknown) =>
  typeof v === "string" && v.length <= 256 && !/[\p{Cc}]/u.test(v)
    ? v.trim() || undefined
    : undefined;

function link(value: unknown) {
  const url = text(value);
  if (!url || !URL.canParse(url)) return;
  const parsed = new URL(url);
  if (
    !["http:", "https:"].includes(parsed.protocol) || parsed.username ||
    parsed.password || parsed.search || parsed.hash
  ) return;
  return parsed.href;
}

function port(value: unknown) {
  if (typeof value === "string" && /^\d{1,5}$/.test(value)) {
    value = Number(value);
  }
  return typeof value === "number" && Number.isInteger(value) && value > 0 &&
      value <= 65535
    ? value
    : undefined;
}

// No source paths, capabilities, redirects or request headers leave the app.
async function read(path: string, request: typeof fetch): Promise<unknown> {
  try {
    const res = await request("http://127.0.0.1:9000/api/" + path, {
      redirect: "error",
      credentials: "omit",
      signal: AbortSignal.timeout(1500),
    });
    const cap = 2 * 1024 * 1024;
    if (
      !res.ok || !res.body || Number(res.headers.get("content-length")) > cap
    ) {
      await res.body?.cancel();
      return;
    }
    let size = 0, json = "";
    const decoder = new TextDecoder("utf-8", { fatal: true });
    for await (const chunk of res.body) {
      if ((size += chunk.length) > cap) return;
      json += decoder.decode(chunk, { stream: true });
    }
    return JSON.parse(json + decoder.decode());
  } catch {
    return;
  }
}

function unit(raw: unknown, states: Map<string, Fields>) {
  const id = text(raw) ?? text(object(raw).id);
  if (!id) return [];
  const data = { ...states.get(id), ...object(raw) };
  const ports = [
    ...new Set(
      [data.port, ...list(data.ports), ...list(data.declared_ports)]
        .map(port).filter((n) => n !== undefined),
    ),
  ];
  return [{
    id,
    ports,
    kind: text(data.kind),
    state: text(data.state),
    component: text(data.component),
    health: text(data.health),
  }];
}

function project(row: Fields, id: string, states: Map<string, Fields>) {
  const owner = row.livelife === undefined ? row : object(row.livelife);
  const runtime = row.runtime === undefined ? row : object(row.runtime);
  const units = list(runtime.units).flatMap((u) => unit(u, states));
  const kinds = units.map((u) => u.kind);
  const links = list(owner.liveLinks).map(link).filter((url) =>
    url !== undefined
  );

  return {
    id,
    name: text(row.name),
    matchStatus: text(row.matchStatus),
    category: text(owner.category),
    status: text(owner.status),
    github: link(owner.github),
    site: link(owner.site),
    blog: link(owner.blog),
    liveLinks: [...new Set(links)],
    kind: text(runtime.kind) ?? (kinds.includes("web") ? "web" : kinds[0]),
    managed: runtime.managed === true,
    exempt: runtime.exempt === true || units.some((u) => u.state === "exempt"),
    runtimeStatus: text(row.runtimeStatus),
    units,
  };
}

type Project = ReturnType<typeof project>;
export type Directory = {
  source: "unified" | "projects";
  byPath: Map<string, Project>;
  stale: boolean;
};

export async function readDirectory(
  root: string,
  previous?: Directory,
  request = fetch,
): Promise<Directory | undefined> {
  for (const source of ["unified", "projects"] as const) {
    const data = object(
      await read(
        source === "unified" ? "projects/unified" : "projects",
        request,
      ),
    );
    // A temporarily unavailable human source must not erase previously
    // resolved links and categories or claim a fresh match.
    if (data.livelifeAvailable === false && previous) {
      return { ...previous, stale: true };
    }
    const rows = new Map<string, { id: string; row: Fields }>();
    const ids = new Set<string>();
    for (const item of list(data.items ?? data.projects)) {
      const row = object(item);
      const path = text(row.localPath), id = text(row.key ?? row.id);
      if (row.existsOnDisk === false) continue;
      if (!path || !id || path !== row.localPath) continue;
      const name = basename(path);
      const full = join(root, name);
      if (
        !name || shouldSkipDir(name) || name.includes("\\") ||
        (path !== name && path !== full) || rows.has(full) || ids.has(id)
      ) continue;
      rows.set(full, { id, row });
      ids.add(id);
    }
    if (!rows.size) continue;
    const states = new Map<string, Fields>();
    if (
      [...rows.values()].some(({ row }) =>
        list(row.units).some((u) => typeof u === "string")
      )
    ) {
      for (const item of list(await read("status", request))) {
        const state = object(item);
        const id = text(state.id);
        if (id) states.set(id, state);
      }
    }
    const byPath = new Map<string, Project>();
    for (const [path, { row, id }] of rows) {
      byPath.set(path, project(row, id, states));
    }
    return { source, byPath, stale: data.livelifeAvailable === false };
  }
  return previous && { ...previous, stale: true };
}

function runtime(project: Project, stale: boolean) {
  const facts = unknownRuntimeFacts();
  if (project.kind === "web") facts.kind = "web";
  if (["mac", "android", "native"].includes(project.kind ?? "")) {
    facts.kind = "native";
  }
  if (project.managed) facts.management.state = "managed";
  for (const u of project.units) {
    if (!stale && u.state === "running" && project.managed) {
      facts.management.manager = "running";
    }
    if ((u.kind ?? project.kind) !== "web") continue;
    const role = u.component === "api" || /-api$/.test(u.id)
      ? "backend"
      : "frontend";
    if (!u.ports.length || facts.ports[role]) continue;
    facts.ports[role] = u.ports[0];
    if (!stale && u.state === "running" && /^2\d\d$/.test(u.health ?? "")) {
      facts.reachability[role] = "reachable";
    }
  }
  return facts;
}

// Only locally eligible workspaces may acquire metadata. Never derive task
// destinations, probes, executable commands or browser actions from a catalog.
export function alignedSnapshot(
  snapshot: ProjectsResponse,
  directory?: Directory,
) {
  const local = new Map(snapshot.projects.map((row) => [row.path, row]));
  const projects: Array<
    ProjectsResponse["projects"][number] & { catalog?: Project }
  > = [];
  for (const [path, catalog] of directory?.byPath ?? []) {
    const row = local.get(path);
    if (!row) continue;
    projects.push({
      ...row,
      catalog,
      runtime: runtime(catalog, !!directory?.stale),
    });
    local.delete(path);
  }
  const matched = projects.length;
  projects.push(...local.values());
  return {
    ...snapshot,
    projects,
    directory: {
      source: directory?.source ?? "filesystem",
      stale: directory?.stale ?? false,
      matched,
      localOnly: local.size,
    },
  };
}
