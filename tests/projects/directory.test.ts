import { assert, assertEquals } from "@std/assert";
import { join } from "node:path";
import {
  alignedSnapshot,
  readDirectory,
} from "../../backend/projects/backend/directory.ts";
import { scanRoot } from "../../backend/projects/backend/scan.ts";
import {
  createApp,
  type ProjectsResponse,
} from "../../backend/projects/backend/server.ts";
import { ProjectStore } from "../../backend/projects/db/store.ts";

const sample = {
  id: "a",
  name: "Display",
  localPath: "Alpha",
  category: "Tools",
  status: "active",
  kind: "web",
  github: "https://example.org/repo",
  site: "https://example.org/",
  notes: "PRIVATE_SENTINEL",
  units: [{ id: "a-web", port: 4200, health: "200", state: "running" }, {
    id: "a-api",
    ports: [4201, 4201, true, 0, 65536],
  }],
};
function responder(results: unknown[], paths: string[]): typeof fetch {
  return (input, init) => {
    paths.push(String(input));
    if (
      init?.redirect !== "error" || init.credentials !== "omit" ||
      !init.signal || init.headers ||
      init.body || (init.method && init.method !== "GET")
    ) throw new Error("unsafe request");
    const result = results.shift();
    if (result instanceof Error) return Promise.reject(result);
    return Promise.resolve(
      result instanceof Response ? result : Response.json(result),
    );
  };
}
const base = "http://127.0.0.1:9000/api/";
const root = "/workspace";

Deno.test("unified metadata joins only eligible children and leaves SQLite and Git identities intact", async () => {
  const dir = await Deno.makeTempDir();
  const store = new ProjectStore(join(dir, ".snapshot.sqlite3"));
  let preferred: ReadonlyMap<string, unknown> | undefined;
  const app = createApp({
    root: dir,
    store,
    rescanMs: 0,
    scan: (r) =>
      scanRoot(r, { preferred, excluded: new Set([join(dir, "Held")]) }),
  });
  try {
    for (const name of ["Alpha", "Extra", "Ignored", "Held"]) {
      await Deno.mkdir(join(dir, name));
    }
    await Deno.writeTextFile(
      join(dir, "Ignored", ".project-status-ignore"),
      "",
    );
    await Deno.symlink(join(dir, "Alpha"), join(dir, "Alias"));
    const paths: string[] = [];
    const projects = [
      sample,
      ...[
        "Alias",
        "Ignored",
        "Held",
        "Absent",
        "../Extra",
        ".hidden",
        "_abandoned",
        "sub/Extra",
      ].map((localPath) => ({ ...sample, localPath, id: localPath })),
      { ...sample, id: "shadow", localPath: join(dir, "Alpha") },
      { ...sample, localPath: "Extra" },
    ];
    const directory = await readDirectory(
      dir,
      undefined,
      responder([{ projects }], paths),
    );
    assertEquals(paths, [base + "projects/unified"]);
    preferred = directory?.byPath;
    await app.scanNow();
    const res = await app.fetch(new Request("http://localhost/api/projects"));
    const snapshot: ProjectsResponse = await res.json();
    const result = alignedSnapshot(snapshot, directory);
    assertEquals(result.directory, {
      source: "unified",
      matched: 1,
      localOnly: 1,
      stale: false,
    });
    assertEquals(result.projects.map((p) => p.name), ["Alpha", "Extra"]);
    const [first, last] = result.projects;
    assertEquals(first.catalog?.category, "Tools");
    assertEquals(first.catalog?.status, "active");
    assertEquals(first.catalog?.github, sample.github);
    assertEquals(first.catalog?.site, sample.site);
    assertEquals(first.catalog?.units[1].ports, [4201]);
    assertEquals(first.runtime?.ports.frontend, 4200);
    assertEquals(first.runtime?.ports.backend, 4201);
    assertEquals(first.runtime?.reachability.frontend, "reachable");
    assertEquals(first.runtime?.ports.frontend_endpoint, null);
    assert(!last.catalog);
    assert(!JSON.stringify(result).includes("PRIVATE_SENTINEL"));
    assert(!JSON.stringify(store.listProjects()).includes(sample.github));
    assertEquals(alignedSnapshot(snapshot).projects, snapshot.projects);
  } finally {
    app.close();
    store.close();
    await Deno.remove(dir, { recursive: true });
  }
});

Deno.test("legacy directory resolves unit IDs with a single status request and switches back to unified", async () => {
  const paths: string[] = [];
  const legacy = await readDirectory(
    root,
    undefined,
    responder([
      new Response(null, { status: 404 }),
      { projects: [{ ...sample, units: ["a-web", "a-api"] }] },
      [{ id: "a-web", port: "4100" }, {
        id: "a-api",
        port: "-",
        declared_ports: [4101],
      }],
    ], paths),
  );
  assertEquals(
    paths,
    ["projects/unified", "projects", "status"].map((p) => base + p),
  );
  assertEquals(legacy?.source, "projects");
  assertEquals(
    legacy?.byPath.get(join(root, "Alpha"))?.units.map((u) => u.ports),
    [[4100], [4101]],
  );
  const next = await readDirectory(
    root,
    legacy,
    responder([{ projects: [sample] }], paths),
  );
  assertEquals(next?.source, "unified");
  assertEquals(next?.byPath.get(join(root, "Alpha"))?.units[0].ports, [4200]);
});

Deno.test("offline and malformed responses preserve the last known directory and cold starts use disk", async () => {
  const fetchOffline = responder([new Error("offline"), new Response("{")], []);
  assertEquals(await readDirectory(root, undefined, fetchOffline), undefined);
  const good = await readDirectory(
    root,
    undefined,
    responder([{ projects: [sample] }], []),
  );
  const cached = await readDirectory(
    root,
    good,
    responder([{ projects: [null] }, { projects: [] }], []),
  );
  assert(cached?.stale);
  assertEquals(cached.byPath, good?.byPath);
  const snapshot: ProjectsResponse = {
    version: "1",
    scanned_at: null,
    duration_ms: null,
    projects: [{
      name: "Alpha",
      path: join(root, "Alpha"),
      is_git: false,
      has_remote: false,
      is_dirty: false,
      is_unpushed: false,
      has_multiple_branches: false,
      branch: null,
      changed_count: null,
      ahead_count: null,
      behind_count: null,
      upstream: null,
    }],
  };
  assertEquals(
    alignedSnapshot(snapshot, cached).projects[0].runtime?.reachability
      .frontend,
    "unknown",
  );
  assertEquals(alignedSnapshot(snapshot).directory.source, "filesystem");
});
Deno.test("oversized feeds, unsafe paths and credentials cannot expand workspace access", async () => {
  const parsed = await readDirectory(
    root,
    undefined,
    responder([
      new Response(new Uint8Array(2097153)),
      {
        projects: [
          {
            ...sample,
            site: "https://example.org/?PRIVATE_SENTINEL",
            github: "javascript:PRIVATE_SENTINEL",
            units: ["only"],
          },
          ...[
            "../alpha",
            "/elsewhere/alpha",
            "sub/folder",
            "_abandoned",
            "../workspace/Alpha",
          ].map((p) => ({ id: p, localPath: p })),
        ],
      },
      new Error("no status"),
    ], []),
  );
  assertEquals(parsed?.source, "projects");
  assertEquals(parsed?.byPath.size, 1);
  const row = parsed?.byPath.get(join(root, "Alpha"));
  assert(row);
  assert(!JSON.stringify(row).includes("PRIVATE_SENTINEL"));
  assertEquals(row.units[0].ports, []);
});

Deno.test("platform items keep human links and runtime-only rows separate", async () => {
  const paths: string[] = [];
  const unified = {
    livelifeAvailable: true,
    items: [
      {
        key: "a",
        name: "Display",
        localPath: join(root, "Alpha"),
        existsOnDisk: true,
        matchStatus: "matched",
        livelife: {
          category: "Tools",
          status: "active",
          github: sample.github,
          blog: sample.site,
          liveLinks: [sample.site, sample.site, "file:///PRIVATE_SENTINEL"],
        },
        runtime: {
          managed: true,
          units: [
            {
              id: "a-web",
              kind: "web",
              state: "running",
              port: 4200,
              canOpen: true,
            },
            { id: "a-api", kind: "web", state: "running", port: 4201 },
          ],
        },
      },
      {
        key: "b",
        name: "Beta",
        localPath: "Beta",
        existsOnDisk: true,
        matchStatus: "runtime_only",
        livelife: null,
        runtime: {
          managed: false,
          units: [{ id: "b", state: "exempt", port: null }],
        },
      },
      { key: "c", localPath: "Gamma", existsOnDisk: false },
      { key: "d", localPath: null, matchStatus: "livelife_only" },
    ],
  };
  const result = await readDirectory(
    root,
    undefined,
    responder([unified], paths),
  );
  assertEquals(paths, [base + "projects/unified"]);
  assertEquals(result?.byPath.size, 2);
  const first = result?.byPath.get(join(root, "Alpha"));
  assertEquals(first?.category, "Tools");
  assertEquals(first?.status, "active");
  assertEquals(first?.liveLinks, [sample.site]);
  assertEquals(first?.blog, sample.site);
  assertEquals(first?.github, sample.github);
  assertEquals(first?.kind, "web");
  assertEquals(first?.units.map((u) => u.ports), [[4200], [4201]]);
  const other = result?.byPath.get(join(root, "Beta"));
  assert(other?.exempt);
  assertEquals(other.category, undefined);
  assertEquals(other.units[0].ports, []);
  const stale = await readDirectory(
    root,
    result,
    responder([{
      livelifeAvailable: false,
      items: [unified.items[1]],
    }], []),
  );
  assert(stale?.stale);
  assertEquals(stale.byPath.get(join(root, "Alpha"))?.category, "Tools");
});
