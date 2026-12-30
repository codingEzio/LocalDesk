// Process-local ABI v2 adapter. No supervisor or second listener.
export function platform(writable = false) {
  const read = (key: string) => {
    const variable = "ZP_" + key;
    return Deno.permissions.querySync({ name: "env", variable }).state ===
        "granted"
      ? Deno.env.get(variable)
      : undefined;
  };
  const id = read("ID");
  const verify = read("VERIFY") === "1";
  const port = Number(read("PORT"));
  const data = read("DATA_DIR");
  const cache = read("CACHE_DIR");
  const config = read("CONFIG_DIR");
  const logs = read("LOG_DIR");
  const file = logs + "/" + id + ".jsonl";
  const options: Record<string, string> = {};
  let lock: Deno.FsFile | undefined;
  if (id) {
    if (!data || !cache || !logs || !config || !read("HOST") || !port) {
      throw Error("Incomplete platform environment");
    }
    const text = Deno.readTextFileSync(config + "/config.toml");
    if (!/^schema\s*=\s*1\s*$/m.test(text)) {
      throw Error("Invalid configuration");
    }
    for (const line of text.split("\n")) {
      const match = /^([a-z_]+)\s*=\s*(".*")$/.exec(line);
      if (match) options[match[1]] = JSON.parse(match[2]);
    }
    if (options.path) Deno.env.set("PATH", options.path);
    if (writable) {
      lock = Deno.openSync(data + "/write.lock", {
        write: true,
        create: true,
        mode: 0o600,
      });
      if (!lock.tryLockSync(true)) throw Error("Another writer is active");
    }
  }
  function log(evt: string, ms: number) {
    if (!id) return;
    try {
      if (Deno.statSync(file).size >= 2097152) {
        Deno.renameSync(file, file + ".1");
      }
    } catch (err) {
      if (!(err instanceof Deno.errors.NotFound)) throw err;
    }
    Deno.writeTextFileSync(
      file,
      JSON.stringify({
        ts: new Date().toISOString(),
        id,
        lvl: "info",
        evt,
        ms,
        err: null,
      }) + "\n",
      { create: true, append: true, mode: 0o600 },
    );
  }
  let total = 0, startup = 0;
  const times: number[] = [];
  function measure<T extends Deno.NetAddr>(
    handler: Deno.ServeHandler<T>,
  ): Deno.ServeHandler<T> {
    return async (req, info) => {
      const begin = performance.now();
      total++;
      try {
        return await handler(req, info);
      } finally {
        times.push(performance.now() - begin);
        if (times.length > 512) times.shift();
      }
    };
  }
  function control(
    req: Request,
    check = () => true,
    files: string[] = [],
    extra: Record<string, unknown> = {},
  ) {
    if (!id || req.method !== "GET") return;
    const path = new URL(req.url).pathname;
    const headers = { "cache-control": "no-store" };
    if (path === "/health") {
      let ok = false;
      try {
        ok = check() && Deno.statSync(data!).isDirectory;
      } catch { /* unavailable */ }
      return Response.json({
        ...extra,
        ok,
        id,
        version: extra.version ?? "2",
        revision: options.revision ?? "abi2-fixture",
        pid: Deno.pid,
        uptime_s: performance.now() / 1000,
        db_ok: ok,
      }, { headers, status: ok ? 200 : 503 });
    }
    if (path === "/metrics") {
      const sorted = times.slice().sort((a, b) => a - b);
      const percentile = (q: number) =>
        sorted[Math.ceil(q * sorted.length) - 1] ?? 0;
      let db_bytes = 0;
      for (const f of files) {
        try {
          db_bytes += Deno.statSync(f).size;
        } catch (e) {
          if (!(e instanceof Deno.errors.NotFound)) throw e;
        }
      }
      return Response.json({
        startup_ms: startup,
        rss_bytes: Deno.memoryUsage().rss,
        req_total: total,
        p50_ms: percentile(.5),
        p95_ms: percentile(.95),
        db_bytes,
      }, { headers });
    }
  }
  function ready(stop: () => Promise<void>) {
    startup = performance.now();
    log("ready", startup);
    let closing = false;
    const finish = async () => {
      if (closing) return;
      closing = true;
      const t = performance.now();
      await stop();
      log("shutdown", performance.now() - t);
      lock?.close();
      Deno.exit(0);
    };
    for (const signal of ["SIGTERM", "SIGINT"] as const) {
      Deno.addSignalListener(signal, () => void finish());
    }
  }
  return {
    id,
    verify,
    port,
    data,
    cache,
    config,
    options,
    measure,
    control,
    ready,
  };
}
