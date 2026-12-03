import { describe, expect, it } from "vitest";
import {
  benchmarkPhases,
  cloneArguments,
  cpuGroups,
  parallelQueue,
  parseCpuList,
  validateReusedChanges,
  workloads,
} from "./runner-benchmark.ts";

it("trusts only the exact runner-owned clone source and its Git directory", () => {
  expect(cloneArguments("/source", "/destination")).toEqual([
    "-c",
    "safe.directory=/source",
    "-c",
    "safe.directory=/source/.git",
    "clone",
    "--no-local",
    "--no-hardlinks",
    "--no-checkout",
    "--upload-pack=/usr/bin/git -c 'safe.directory=/source/.git' upload-pack",
    "--",
    "/source",
    "/destination",
  ]);
  expect(() => cloneArguments("relative", "/destination")).toThrow();
  expect(cloneArguments("/a'b", "/destination")).toContain(
    "--upload-pack=/usr/bin/git -c 'safe.directory=/a'\"'\"'b/.git' upload-pack",
  );
});

describe("runner benchmark budgets", () => {
  it("compares shared CPU borrowing without increasing Node or Rust worker counts", () => {
    expect(benchmarkPhases("shared")).toEqual([
      { name: "shared-8-go-2", concurrency: 8, shared: true, goWorkers: 2, jsWorkers: 2 },
      { name: "shared-8-go-4", concurrency: 8, shared: true, goWorkers: 4, jsWorkers: 2 },
    ]);
    expect(benchmarkPhases("partitioned").map(({ concurrency }) => concurrency)).toEqual([2, 4, 8]);
    expect(() => benchmarkPhases("unknown")).toThrow();
  });

  it("reuses only clean workspaces or the deliberately changed compatibility manifests", () => {
    expect(() => validateReusedChanges("", false)).not.toThrow();
    expect(() =>
      validateReusedChanges("package.json\npackages/ts/package.json\npnpm-lock.yaml", true),
    ).not.toThrow();
    expect(() => validateReusedChanges("package.json", false)).toThrow("nothing was reset");
    expect(() => validateReusedChanges("internal/control/state/services.go", true)).toThrow(
      "nothing was reset",
    );
  });

  it.each([
    [2, [6, 6]],
    [4, [3, 3, 3, 3]],
    [8, [2, 2, 2, 2, 1, 1, 1, 1]],
  ] as const)("gives %i workers disjoint CPUs and leaves two for the VM", (workers, sizes) => {
    const available = Array.from({ length: 14 }, (_, index) => index);
    const groups = cpuGroups(available, workers);
    expect(groups.map((group) => group.length)).toEqual(sizes);
    expect(groups.flat().toSorted((a, b) => a - b)).toEqual(available.slice(0, -2));
    expect(new Set(groups.flat()).size).toBe(12);
  });

  it("preserves non-contiguous allowed CPU IDs", () => {
    const available = parseCpuList("2-5,8-13");
    expect(
      cpuGroups(available, 8)
        .flat()
        .toSorted((a, b) => a - b),
    ).toEqual([2, 3, 4, 5, 8, 9, 10, 11]);
  });

  it.each(["", "1-", "-1", "3-1", "1,garbage", "0-4096"])(
    "rejects invalid CPU input %s",
    (input) => {
      expect(() => parseCpuList(input)).toThrow();
    },
  );

  it("refuses overlapping CPUs or a budget without VM headroom", () => {
    expect(() => cpuGroups(Array(14).fill(0), 2)).toThrow();
    expect(() =>
      cpuGroups(
        Array.from({ length: 9 }, (_, index) => index),
        8,
      ),
    ).toThrow();
    expect(() =>
      cpuGroups(
        Array.from({ length: 14 }, (_, index) => index),
        3,
      ),
    ).toThrow();
  });

  it("keeps a fixed eight-task workload and the existing task deadlines", () => {
    expect(workloads.map(({ name, seconds }) => [name, seconds])).toEqual([
      ["go-lint", 600],
      ["go-tests", 600],
      ["go-race-rest", 900],
      ["javascript", 900],
      ["vite-7-init", 900],
      ["go-race-service", 600],
      ["state-shard", 1500],
      ["runtime-shard", 960],
    ]);
  });
});

describe("runner benchmark scheduling", () => {
  it("executes each item once without exceeding the active-worker budget", async () => {
    const first = Promise.withResolvers<void>();
    const second = Promise.withResolvers<void>();
    const started: number[] = [];
    let active = 0;
    let peak = 0;
    const run = parallelQueue([0, 1, 2, 3], 2, async (item) => {
      started.push(item);
      peak = Math.max(peak, ++active);
      if (item === 0) await first.promise;
      if (item === 1) await second.promise;
      active--;
    });
    expect(started).toEqual([0, 1]);
    first.resolve();
    await first.promise;
    second.resolve();
    await run;
    expect(started).toEqual([0, 1, 2, 3]);
    expect(peak).toBe(2);
    expect(active).toBe(0);
  });

  it("joins independent work before returning an error", async () => {
    const pending = Promise.withResolvers<void>();
    let joined = false;
    const failure = new Error("first worker failed");
    const run = parallelQueue([0, 1], 2, async (item) => {
      if (item === 0) throw failure;
      await pending.promise;
      joined = true;
    });
    const result = expect(run).rejects.toMatchObject({ errors: [failure] });
    expect(joined).toBe(false);
    pending.resolve();
    await result;
    expect(joined).toBe(true);
  });

  it("rejects invalid concurrency", async () => {
    await expect(parallelQueue([], 0, async () => {})).rejects.toThrow();
  });
});
