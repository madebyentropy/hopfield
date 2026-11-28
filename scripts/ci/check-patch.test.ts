import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, expect, test } from "vitest";
import { parseDocument } from "yaml";
import * as z from "zod";

const document: unknown = parseDocument(
  readFileSync(new URL("../../.github/workflows/checks.yml", import.meta.url), "utf8"),
).toJS();
const workflow = z
  .object({
    jobs: z.object({
      "go-linux-checks": z.object({
        steps: z.array(z.object({ name: z.string().optional(), run: z.string().optional() })),
      }),
    }),
  })
  .parse(document);
const command = z
  .string()
  .min(1)
  .parse(workflow.jobs["go-linux-checks"].steps.find((step) => step.name === "Check patch")?.run);

const directories: string[] = [];
afterEach(() => {
  for (const directory of directories.splice(0))
    rmSync(directory, { recursive: true, force: true });
});

function fixture() {
  const directory = mkdtempSync(join(tmpdir(), "tnl-check-patch-"));
  directories.push(directory);
  const env = {
    ...process.env,
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_AUTHOR_NAME: "fixture",
    GIT_AUTHOR_EMAIL: "fixture@example.test",
    GIT_COMMITTER_NAME: "fixture",
    GIT_COMMITTER_EMAIL: "fixture@example.test",
  };
  const git = (args: string[], input?: string) =>
    execFileSync("git", args, { cwd: directory, env, encoding: "utf8", input }).trim();
  git(["init", "--quiet", "--initial-branch=main"]);
  const commit = (contents: string, parent?: string) => {
    writeFileSync(join(directory, "fixture.txt"), contents);
    git(["add", "fixture.txt"]);
    const tree = git(["write-tree"]);
    const sha = git(["commit-tree", tree, ...(parent ? ["-p", parent] : [])], "fixture\n");
    git(["update-ref", "HEAD", sha]);
    return sha;
  };
  const check = (base: string) =>
    spawnSync("bash", ["--noprofile", "--norc", "-e", "-c", command], {
      cwd: directory,
      env: { ...env, BASE_SHA: base },
      encoding: "utf8",
    });
  return { commit, check };
}

test("checks only the patch when the base commit exists", () => {
  const f = fixture();
  const base = f.commit("existing whitespace \n");
  f.commit("existing whitespace \nclean addition\n", base);
  const result = f.check(base);
  expect(result.status, result.stderr).toBe(0);
  expect(result.stdout).not.toContain("complete tree");
});

test("rejects whitespace introduced after an available base", () => {
  const f = fixture();
  const base = f.commit("clean\n");
  f.commit("clean\nnew whitespace \n", base);
  const result = f.check(base);
  expect(result.status).not.toBe(0);
  expect(result.stdout).toContain("trailing whitespace");
});

test.each(["f".repeat(40), "0".repeat(40), ""])(
  "checks a clean complete tree when the base is %j",
  (base) => {
    const f = fixture();
    f.commit("clean root\n");
    const result = f.check(base);
    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).toContain("checking the complete tree");
  },
);

test("the missing-base fallback checks earlier commits too", () => {
  const f = fixture();
  const base = f.commit("existing whitespace \n");
  f.commit("existing whitespace \nclean addition\n", base);
  const result = f.check("f".repeat(40));
  expect(result.status).not.toBe(0);
  expect(result.stdout).toContain("trailing whitespace");
});

test("rejects whitespace in an initial root commit", () => {
  const f = fixture();
  f.commit("root whitespace \n");
  const result = f.check("0".repeat(40));
  expect(result.status).not.toBe(0);
  expect(result.stdout).toContain("trailing whitespace");
});
