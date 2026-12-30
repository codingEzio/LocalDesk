import { integrations } from "./integrations.ts";
import { join } from "node:path";
import { local, settings, zp } from "./config.ts";
import { ProjectStore } from "./projects/db/store.ts";
import { scanRoot } from "./projects/backend/scan.ts";
import {
  createApp,
  directoryExists,
  type ProjectsResponse,
} from "./projects/backend/server.ts";
import { createRuntimeProvider } from "./projects/backend/runtime.ts";
import { createLocProvider } from "./projects/backend/loc_job.ts";

/** Own the monitor's migrated scanner, SQLite history and bounded runtime facts. */
export class Workbench {
  private store = new ProjectStore(join(local, "projects.sqlite3"));
  private loc = createLocProvider(
    this.store,
    settings.loc,
    new Set<string>(
      JSON.parse(zp.options.excluded ?? "[]").map((p: string) =>
        p.split("/").pop()
      ),
    ),
  );
  private locTask: Promise<void> = Promise.resolve();
  // Keep last-known rows when selected checkouts are unavailable for observation.
  private excluded = new Set<string>(JSON.parse(zp.options.excluded ?? "[]"));
  private app = createApp({
    observe: (path) => !this.excluded.has(path),
    pathExists: (path) => this.excluded.has(path) || directoryExists(path),
    scan: async (root) => {
      const cached = this.store.listProjects().filter((row) =>
        this.excluded.has(row.path)
      );
      return [...await scanRoot(root, { excluded: this.excluded }), ...cached];
    },
    store: this.store,
    root: settings.projectsRoot,
    rescanMs: 0,
    runtime: createRuntimeProvider(
      settings.projectsRoot,
      settings.runtimeRegistry,
    ),
    loc: {
      refresh: (projects) =>
        this.locTask = this.loc.refresh(
          projects.filter((row) => !this.excluded.has(row.path)),
        ).then(() => this.capture()),
    },
  });
  private snapshot: ProjectsResponse | null = null;
  private fetchedAt: string | null = null;
  private error = "";
  private busy: Promise<void> | null = null;
  private stopped = false;
  private timer?: ReturnType<typeof setTimeout>;
  view() {
    return {
      source: "X-LocalDesk",
      fetchedAt: this.fetchedAt,
      connected: integrations.connected("projects"),
      cachedOnly: [...this.excluded].map((p) => p.split("/").pop()),
      stale: !!this.error,
      error: this.error,
      scanning: !!this.busy,
      snapshot: integrations.connected("projects") ? this.snapshot : null,
    };
  }
  async start() {
    if (integrations.connected("projects")) {
      try {
        await integrations.read("projects", () => this.capture());
        void this.refresh();
      } catch (error) {
        if (integrations.connected("projects")) this.error = String(error);
      }
    }
  }
  private async capture() {
    this.snapshot =
      await (await this.app.fetch(new Request("http://localhost/api/projects")))
        .json();
    this.fetchedAt = new Date().toISOString();
  }
  refresh(): Promise<void> {
    if (this.busy) return this.busy;
    if (this.stopped || !integrations.connected("projects")) {
      return Promise.resolve();
    }
    clearTimeout(this.timer);
    this.busy = (async () => {
      try {
        await integrations.read("projects", async () => {
          await this.app.scanNow();
          await this.locTask;
          await this.capture();
        });
        this.error = "";
      } catch (e) {
        this.error = String(e);
      } finally {
        this.busy = null;
        if (!this.stopped) {
          this.timer = setTimeout(
            () => void this.refresh(),
            settings.projectScanIntervalMs,
          );
        }
      }
    })();
    return this.busy;
  }
  healthy(): boolean {
    return !!this.store.connection.prepare(
      "SELECT 1 FROM sqlite_schema LIMIT 1",
    ).get();
  }
  async stop() {
    this.stopped = true;
    clearTimeout(this.timer);
    this.app.close();
    await this.busy;
    await this.locTask.catch(() => {});
    this.store.close();
  }
}
