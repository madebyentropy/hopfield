import { spawn } from "node:child_process";
import {
  access,
  chmod,
  copyFile,
  mkdir,
  open,
  readFile,
  readdir,
  stat,
  statfs,
  writeFile,
} from "node:fs/promises";
import { hostname } from "node:os";
import { delimiter, dirname, isAbsolute, join, relative } from "node:path";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";

function requiredAt<T>(items: readonly T[], index: number): T {
  const item = items[index];
  if (item === undefined) throw new Error(`missing item at index ${index}`);
  return item;
}

export function cloneArguments(source: string, destination: string): string[] {
  if (!isAbsolute(source) || !isAbsolute(destination))
    throw new Error("expected absolute clone paths");
  return [
    "-c",
    `safe.directory=${source}`,
    "-c",
    `safe.directory=${join(source, ".git")}`,
    "clone",
    "--no-local",
    "--no-hardlinks",
    "--no-checkout",
    // clone's local transport does not pass command-line safe.directory to upload-pack.
    `--upload-pack=/usr/bin/git -c 'safe.directory=${join(source, ".git").replaceAll("'", "'\"'\"'")}' upload-pack`,
    "--",
    source,
    destination,
  ];
}

export function cpuGroups(available: readonly number[], concurrency: number): number[][] {
  if (
    ![2, 4, 8].includes(concurrency) ||
    available.length < concurrency + 2 ||
    new Set(available).size !== available.length ||
    available.some((cpu) => !Number.isSafeInteger(cpu) || cpu < 0)
  ) {
    throw new Error("expected unique CPU IDs and two CPUs reserved outside the workers");
  }
  const workers = available.slice(0, -2);
  const groups = Array.from({ length: concurrency }, () => [] as number[]);
  for (const [index, cpu] of workers.entries()) requiredAt(groups, index % concurrency).push(cpu);
  return groups;
}

type Phase = {
  name: string;
  concurrency: number;
  shared: boolean;
  goWorkers?: number;
  jsWorkers?: number;
};

export function benchmarkPhases(profile: string): Phase[] {
  if (profile === "partitioned") {
    return [2, 4, 8].map((concurrency) => ({
      name: `jobs-${concurrency}`,
      concurrency,
      shared: false,
    }));
  }
  if (profile === "shared") {
    return [2, 4].map((goWorkers) => ({
      name: `shared-8-go-${goWorkers}`,
      concurrency: 8,
      shared: true,
      goWorkers,
      jsWorkers: 2,
    }));
  }
  throw new Error("profile must be partitioned or shared");
}

export function validateReusedChanges(changes: string, compatibility: boolean): void {
  const allowed = compatibility
    ? ["package.json", "packages/ts/package.json", "pnpm-lock.yaml"]
    : [];
  if (changes.split("\n").some((file) => file && !allowed.includes(file)))
    throw new Error("unexpected changes in reused workspace; nothing was reset");
}

export function parseCpuList(list: string): number[] {
  return list.split(",").flatMap((part) => {
    if (!/^\d+(?:-\d+)?$/.test(part)) throw new Error("invalid CPU list");
    const [start, end = start] = part.split("-").map(Number);
    if (start === undefined || end === undefined || start > end || end > 4095)
      throw new Error("invalid CPU range");
    return Array.from({ length: end - start + 1 }, (_, index) => start + index);
  });
}

export async function parallelQueue<T>(
  items: readonly T[],
  concurrency: number,
  operation: (item: T, worker: number) => Promise<void>,
): Promise<void> {
  if (!Number.isSafeInteger(concurrency) || concurrency < 1)
    throw new Error("concurrency must be a positive integer");
  let next = 0;
  const workers = Array.from({ length: concurrency }, async (_, worker) => {
    for (;;) {
      const index = next++;
      if (index >= items.length) return;
      await operation(requiredAt(items, index), worker);
    }
  });
  // join every worker even when one fails; callers must not leave owned work running.
  const outcomes = await Promise.allSettled(workers);
  const failures = outcomes.filter((outcome) => outcome.status === "rejected");
  if (failures.length) throw new AggregateError(failures.map((failure) => failure.reason));
}

export const workloads = [
  { name: "go-lint", command: "task go:lint", seconds: 600 },
  { name: "go-tests", command: "task go:test", seconds: 600 },
  { name: "go-race-rest", command: "task go:test:race:rest", seconds: 900 },
  { name: "javascript", command: "task js:check", seconds: 900 },
  {
    name: "vite-7-init",
    command: "task go:test:integration:cli:init:run RUN=vite:",
    seconds: 900,
  },
  { name: "go-race-service", command: "task go:test:race:service", seconds: 600 },
  {
    name: "state-shard",
    command: "task go:test:integration:state:shard SHARD=3/16",
    seconds: 1500,
  },
  {
    name: "runtime-shard",
    command: "task go:test:integration:runtime:shard SHARD=1/16",
    seconds: 960,
  },
] as const;

type Slot = { user: string; directory: string; path: string };
type Measurement = {
  name: string;
  user: string;
  cpus: number[];
  goWorkers: number;
  jsWorkers: number;
  queuedSeconds: number;
  elapsedSeconds: number;
  exitCode: number;
};

async function command(
  program: string,
  args: string[],
  cwd?: string,
  quiet = false,
): Promise<string> {
  const child = spawn(program, args, {
    cwd,
    env: {
      PATH: "/usr/sbin:/usr/bin:/sbin:/bin",
      HOME: "/root",
      LANG: "C.UTF-8",
      NODE_ENV: "test",
    },
    stdio: ["ignore", "pipe", quiet ? "ignore" : "inherit"],
  });
  let output = "";
  child.stdout.setEncoding("utf8");
  child.stdout.on("data", (chunk: string) => (output += chunk));
  const exitCode = await new Promise<number>((resolve, reject) => {
    child.once("error", reject);
    child.once("exit", (code) => resolve(code ?? 1));
  });
  if (exitCode) throw new Error(`${program} exited ${exitCode}`);
  return output.trim();
}

async function main() {
  if (process.platform !== "linux" || process.getuid?.() !== 0 || hostname() !== "hub-tnl-ci")
    throw new Error("this opt-in benchmark requires root inside hub-tnl-ci");
  const { values } = parseArgs({
    options: {
      source: { type: "string" },
      tools: { type: "string" },
      path: { type: "string" },
      run: { type: "string" },
      output: { type: "string" },
      profile: { type: "string", default: "partitioned" },
      "reuse-run": { type: "string" },
    },
  });
  const { source, tools, path, run, output } = values;
  const phases = benchmarkPhases(values.profile ?? "partitioned");
  const reuseRun = values["reuse-run"] || undefined;
  if (
    !source ||
    !tools ||
    !path ||
    !run ||
    !output ||
    ![source, tools, output].every(isAbsolute) ||
    !/^\d+-\d+$/.test(run) ||
    (reuseRun !== undefined && !/^\d+-\d+$/.test(reuseRun)) ||
    relative(source, output) !== "bench-results/runner-benchmark"
  ) {
    throw new Error("expected absolute source/tools/output paths and a numeric Actions run ID");
  }
  const outputDirectory = output;
  const owner = await stat(source);
  await mkdir(outputDirectory, { recursive: true });
  try {
    const status = await readFile("/proc/self/status", "utf8");
    const allowed = /^Cpus_allowed_list:\s*(.+)$/m.exec(status)?.[1];
    if (!allowed) throw new Error("could not read the coordinator's allowed CPUs");
    const cpus = parseCpuList(allowed);
    cpuGroups(cpus, 8);
    const disk = await statfs("/home");
    if (disk.bavail * disk.bsize < 25 * 1024 ** 3)
      throw new Error("at least 25 GiB free guest disk is required; no caches were removed");
    async function actionWorkers() {
      const names = await readdir("/proc");
      const workers = await Promise.all(
        names
          .filter((name) => /^\d+$/.test(name))
          .map(async (pid) => {
            try {
              return (await readFile(`/proc/${pid}/comm`, "utf8")).trim() === "Runner.Worker"
                ? pid
                : undefined;
            } catch {
              return undefined;
            }
          }),
      );
      return workers.filter((pid) => pid !== undefined);
    }
    const initialWorkers = await actionWorkers();
    if (initialWorkers.length !== 1)
      throw new Error(
        "expected only this benchmark's Actions worker; leave other runner jobs alone",
      );
    await mkdir(output, { recursive: true });
    const root = `/opt/tnl-ci-benchmark/${run}`;
    await mkdir(dirname(root), { recursive: true });
    await mkdir(root); // never overwrite a previous or concurrent measurement.
    const fallback = join(root, "bin");
    await mkdir(fallback);
    const toolPaths = path.split(delimiter).filter((entry) => entry.startsWith(`${tools}/`));
    if (!toolPaths.length) throw new Error("no pinned mise tool paths were supplied");
    const versions = [
      ...new Set(
        toolPaths.map((entry) => {
          const parts = relative(tools, entry).split("/");
          const [tool, version] = parts;
          if (!tool || !version || parts.some((part) => part === ".."))
            throw new Error("invalid mise tool path");
          return join(tool, version);
        }),
      ),
    ];
    // go-installed helpers can be in GOBIN rather than a separate mise tool directory.
    // copy those verified, standalone binaries without changing another user's GOROOT.
    for (const name of [
      "goimports",
      "staticcheck",
      "govulncheck",
      "sqlc",
      "oapi-codegen",
      "pebble",
    ]) {
      let found = "";
      for (const directory of toolPaths) {
        const candidate = join(directory, name);
        try {
          await access(candidate);
          found = candidate;
          break;
        } catch {
          // a tool need not appear in every PATH directory.
        }
      }
      if (!found.startsWith(`${tools}/`)) throw new Error(`missing pinned ${name}`);
      await copyFile(found, join(fallback, name));
      await chmod(join(fallback, name), 0o755);
    }
    const sourceHead = await command(
      "git",
      ["-c", `safe.directory=${source}`, "rev-parse", "HEAD"],
      source,
    );
    let head = sourceHead;
    const slots: Slot[] = [];
    for (let index = 0; index < workloads.length; index++) {
      const user = `runner${index + 1}`;
      await command("id", [user]);
      const installs = `/home/${user}/.local/share/mise/installs`;
      for (const version of versions) {
        const destination = join(installs, version);
        try {
          await access(destination);
        } catch {
          await command("install", ["-d", "-o", user, "-g", user, dirname(destination)]);
          await command("cp", ["--archive", "--reflink=auto", join(tools, version), destination]);
          await command("chown", ["-R", `${user}:${user}`, destination]);
        }
      }
      const directory = `/home/${user}/.cache/tnl-ci-benchmark/${reuseRun ?? run}`;
      if (reuseRun) {
        const git = ["-c", `safe.directory=${directory}`, "-C", directory];
        const slotHead = await command("git", [...git, "rev-parse", "HEAD"]);
        if (!/^[a-f0-9]{40}$/.test(slotHead)) throw new Error("invalid reused workload HEAD");
        if (index === 0) head = slotHead;
        if (slotHead !== head) throw new Error("reused workspaces must have the same HEAD");
        const changes = await command("git", [...git, "diff", "--name-only", "HEAD"]);
        validateReusedChanges(changes, workloads[index]?.name === "vite-7-init");
        const pinnedTools = await command("git", [...git, "show", "HEAD:mise.toml"]);
        if (pinnedTools !== (await readFile(join(source, "mise.toml"), "utf8")).trim())
          throw new Error("reused workload and coordinator must use the same pinned tools");
      } else {
        await command("install", ["-d", "-o", user, "-g", user, dirname(directory)]);
        await command("git", cloneArguments(source, directory));
        await command("git", ["checkout", "--detach", head], directory);
        await command("chown", ["-R", `${user}:${user}`, directory]);
      }
      slots.push({
        user,
        directory,
        path: [
          fallback,
          ...toolPaths.map((entry) => installs + entry.slice(tools.length)),
          "/usr/local/bin",
          "/usr/bin",
          "/bin",
        ].join(delimiter),
      });
    }

    const units = new Set<string>();
    let interrupted = false;
    let phase = "warmup";
    const stop = async () => {
      interrupted = true;
      await Promise.allSettled(
        [...units].map((unit) => command("systemctl", ["stop", unit], undefined, true)),
      );
    };
    process.once("SIGTERM", () => void stop());
    process.once("SIGINT", () => void stop());
    const metrics = await open(join(output, "pressure.ndjson"), "wx", 0o644);
    let sampling = Promise.resolve();
    const sample = async () => {
      const disk = await statfs("/home");
      const freeDiskBytes = disk.bavail * disk.bsize;
      const files = await Promise.all(
        [
          "/proc/stat",
          "/proc/loadavg",
          "/proc/meminfo",
          "/proc/diskstats",
          "/proc/pressure/cpu",
          "/proc/pressure/memory",
          "/proc/pressure/io",
        ].map(async (file) => [file, await readFile(file, "utf8")]),
      );
      await metrics.write(
        JSON.stringify({
          at: new Date().toISOString(),
          phase,
          freeDiskBytes,
          files: Object.fromEntries(files),
        }) + "\n",
      );
      const workers = await actionWorkers();
      if (workers.length !== 1 || workers[0] !== initialWorkers[0] || freeDiskBytes < 5 * 1024 ** 3)
        await stop();
    };
    const timer = setInterval(() => {
      sampling = sampling.then(sample).catch(async (error: unknown) => {
        console.error(error);
        await stop();
      });
    }, 2000);
    async function measure(
      index: number,
      assigned: number[],
      shell: string,
      seconds: number,
      queuedAt: number,
      goWorkers = assigned.length,
      jsWorkers = goWorkers,
    ): Promise<Measurement> {
      if (interrupted)
        throw new Error("benchmark interrupted or another Actions job joined the VM");
      const slot = requiredAt(slots, index);
      const name = requiredAt(workloads, index).name;
      const unit = `tnl-ci-bench-${run}-${phase}-${index + 1}.service`;
      const log = await open(join(outputDirectory, `${phase}-${name}.log`), "wx", 0o644);
      const started = performance.now();
      const env = {
        HOME: `/home/${slot.user}`,
        USER: slot.user,
        LOGNAME: slot.user,
        PATH: slot.path,
        LANG: "C.UTF-8",
        CI: "true",
        GITHUB_ACTIONS: "true",
        ImageOS: "ubuntu24",
        GOMAXPROCS: String(goWorkers),
        GOFLAGS: `-p=${goWorkers}`,
        VITEST_MAX_WORKERS: String(jsWorkers),
        RAYON_NUM_THREADS: String(jsWorkers),
        BINARYEN_CORES: String(jsWorkers),
        PNPM_CONFIG_GLOBAL_SHIMS: '{"node":false}',
        GIT_CONFIG_GLOBAL: "/dev/null",
        GIT_CONFIG_NOSYSTEM: "1",
      };
      console.log(`${phase}: ${name} on ${slot.user}, CPUs ${assigned.join(",")}`);
      units.add(unit);
      const child = spawn(
        "systemd-run",
        [
          "--quiet",
          "--wait",
          "--pipe",
          "--collect",
          `--unit=${unit}`,
          `--uid=${slot.user}`,
          `--gid=${slot.user}`,
          `--working-directory=${slot.directory}`,
          `--property=AllowedCPUs=${assigned.join(",")}`,
          `--property=RuntimeMaxSec=${seconds}`,
          "--property=TimeoutStopSec=15s",
          "--property=KillMode=control-group",
          ...Object.entries(env).map(([key, value]) => `--setenv=${key}=${value}`),
          "/bin/bash",
          "-euo",
          "pipefail",
          "-c",
          // verify that the kernel CPU boundary, not just tool worker settings, took effect.
          `node -e 'if (require("node:os").availableParallelism() !== ${assigned.length}) throw new Error("CPU boundary was not applied")'\n` +
            shell,
        ],
        { stdio: ["ignore", log.fd, log.fd] },
      );
      let exitCode: number;
      try {
        exitCode = await new Promise<number>((resolve, reject) => {
          child.once("error", reject);
          child.once("exit", (code) => resolve(code ?? 1));
        });
      } finally {
        // systemd joins and kills the whole owned cgroup on timeout or cancellation.
        await command("systemctl", ["stop", unit], undefined, true).catch(() => {});
        units.delete(unit);
        await log.close();
      }
      const measurement = {
        name,
        user: slot.user,
        cpus: assigned,
        goWorkers,
        jsWorkers,
        queuedSeconds: (started - queuedAt) / 1000,
        elapsedSeconds: (performance.now() - started) / 1000,
        exitCode,
      };
      console.log(JSON.stringify({ phase, ...measurement }));
      return measurement;
    }
    const report: {
      head: string;
      sourceHead: string;
      reuseRun: string | null;
      cpus: number[];
      reservedCpus: number[];
      scope: string;
      warmup: Measurement[];
      phases: {
        name: string;
        shared: boolean;
        concurrency: number;
        elapsedSeconds: number;
        jobs: Measurement[];
      }[];
    } = {
      head,
      sourceHead,
      reuseRun: reuseRun ?? null,
      cpus,
      reservedCpus: cpus.slice(-2),
      scope: "fixed eight-task sample, private per-user caches; not full CI qualification",
      warmup: [],
      phases: [],
    };
    let saving = Promise.resolve();
    function save() {
      const json = JSON.stringify(report, null, 2) + "\n";
      saving = saving.then(() =>
        writeFile(join(outputDirectory, "report.json"), json, { mode: 0o644 }),
      );
      return saving;
    }
    try {
      await sample();
      if (!reuseRun) {
        const warmGroups = cpuGroups(cpus, 2);
        const started = performance.now();
        await parallelQueue(workloads, 2, async (workload, worker) => {
          const index = workloads.indexOf(workload);
          const compatibility =
            workload.name === "vite-7-init"
              ? "pnpm --workspace-root add --save-dev --save-exact --ignore-scripts vitest@5.0.0 @vitest/coverage-v8@5.0.0\npnpm --filter @madebyentropy/tnl add --save-dev --save-exact --ignore-scripts vite@7.0.0\n"
              : "";
          const measurement = await measure(
            index,
            requiredAt(warmGroups, worker),
            "pnpm install --frozen-lockfile --no-runtime\n" +
              compatibility +
              "task js:build\ngo test -run '^$' ./...\ngo test -race -run '^$' ./...\ngo env GOCACHE GOMODCACHE\n",
            1200,
            started,
          );
          report.warmup.push(measurement);
          await save();
          if (measurement.exitCode) {
            await stop();
            throw new Error(`${workload.name} cache warmup failed; inspect its retained log`);
          }
        });
      }
      if (report.warmup.some((item) => item.exitCode))
        throw new Error("cache warmup failed; no comparison is valid");
      for (const config of phases) {
        phase = config.name;
        const { concurrency } = config;
        const groups = config.shared
          ? Array.from({ length: concurrency }, () => cpus.slice(0, -2))
          : cpuGroups(cpus, concurrency);
        const started = performance.now();
        const measurement = {
          name: phase,
          shared: config.shared,
          concurrency,
          elapsedSeconds: 0,
          jobs: [] as Measurement[],
        };
        report.phases.push(measurement);
        await parallelQueue(workloads, concurrency, async (workload, worker) => {
          measurement.jobs.push(
            await measure(
              workloads.indexOf(workload),
              requiredAt(groups, worker),
              // invalidate test results, not compiled packages: every phase executes assertions.
              "go clean -testcache\n" + workload.command,
              workload.seconds,
              started,
              config.goWorkers,
              config.jsWorkers,
            ),
          );
          await save();
        });
        measurement.elapsedSeconds = (performance.now() - started) / 1000;
        await save();
      }
    } finally {
      clearInterval(timer);
      await stop();
      await sampling;
      await metrics.close();
      await save();
    }
    if (report.phases.some((item) => item.jobs.some((job) => job.exitCode)))
      throw new Error("one or more measured tasks failed; inspect report.json and retained logs");
  } catch (error) {
    await writeFile(join(outputDirectory, "failure.txt"), String(error) + "\n", { mode: 0o644 });
    throw error;
  } finally {
    // reports must remain removable by the runner's next checkout, including after failure.
    await command("chown", ["-R", `${owner.uid}:${owner.gid}`, outputDirectory]);
    await command("chown", [`${owner.uid}:${owner.gid}`, dirname(outputDirectory)]);
  }
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  main().catch((error: unknown) => {
    console.error(error);
    process.exitCode = 1;
  });
}
