import { execFile } from "node:child_process";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { expect, test } from "vitest";

const execute = promisify(execFile);
const cwd = fileURLToPath(new URL("../../../", import.meta.url));
const release = "a".repeat(64);

test.each([
  {
    script: "scripts/check-reader-load.ts",
    args: ["--site", "https://keepthisalive.com"],
    message: "only loopback or the explicitly approved production origin is allowed",
  },
  {
    script: "scripts/check-reader-load.ts",
    args: ["--site", "https://start.keepthisalive.com", "--allow-production-load"],
    message: "only loopback or the explicitly approved production origin is allowed",
  },
  {
    script: "scripts/check-reader-load.ts",
    args: [
      "--site",
      "https://keepthisalive.com",
      "--allow-production-load",
      "--target",
      "https://unrelated.example.test",
      "--run",
      `srun_${"A".repeat(22)}`,
    ],
    message: "a direct target needs an exact production hostname and --run",
  },
])(
  "rejects unsafe reader arguments before making requests: $args",
  async ({ script, args, message }) => {
    await expect(
      execute(
        process.execPath,
        [
          `demos/keepalive/${script}`,
          "--manifest",
          "/nonexistent/manifest.json",
          "--release",
          release,
          "--report",
          "/nonexistent/report.ndjson",
          ...args,
        ],
        { cwd, timeout: 5_000 },
      ),
    ).rejects.toMatchObject({ code: 1, stderr: expect.stringContaining(message) });
  },
);

test.each([
  {
    script: "scripts/check-restart.ts",
    args: ["--release", release, "--profile-dir", "/nonexistent/profile"],
  },
  {
    script: "tests/handoff.ts",
    args: ["--site", "https://keepthisalive.com", "--start", "https://start.keepthisalive.com"],
  },
])("requires approval before production lifecycle work: $script", async ({ script, args }) => {
  await expect(
    execute(process.execPath, [`demos/keepalive/${script}`, ...args], { cwd, timeout: 5_000 }),
  ).rejects.toMatchObject({
    code: 1,
    stderr: expect.stringContaining("explicitly approve the production lifecycle check"),
  });
});
