import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { parse } from "yaml";
import { z } from "zod";

const workflowSchema = z.object({
  jobs: z.record(
    z.string(),
    z.object({
      "runs-on": z.string(),
      permissions: z.record(z.string(), z.string()).optional(),
    }),
  ),
});

function workflow(name: string) {
  return workflowSchema.parse(
    parse(readFileSync(new URL(`../../.github/workflows/${name}.yml`, import.meta.url), "utf8")),
  );
}

describe("CI runner trust boundaries", () => {
  it("keeps every release job explicitly GitHub-hosted", () => {
    const { jobs } = workflow("release");
    expect(Object.keys(jobs).length).toBeGreaterThan(0);
    for (const job of Object.values(jobs)) {
      expect(job["runs-on"]).toBe("ubuntu-latest");
    }
  });

  it("keeps macOS and cloud-authenticated checks outside the shared VM", () => {
    const { jobs } = workflow("checks");
    expect(jobs["go-macos"]?.["runs-on"]).toBe("macos-latest");
    expect(jobs["dns-e2e"]?.["runs-on"]).toBe("ubuntu-latest");
    for (const job of Object.values(jobs)) {
      if (job.permissions?.["id-token"] === "write") {
        expect(job["runs-on"]).toBe("ubuntu-latest");
      }
    }
  });

  it.each(["checks", "integration", "load", "connect", "fuzz", "go-api", "release"])(
    "%s never places an OIDC-enabled job in the shared VM",
    (name) => {
      for (const job of Object.values(workflow(name).jobs)) {
        if (job.permissions?.["id-token"] === "write") {
          expect(job["runs-on"]).toBe("ubuntu-latest");
        }
      }
    },
  );

  it.each(["checks", "integration", "load", "connect", "fuzz", "go-api"])(
    "%s provides hosted fallback and fork exclusion for every selectable job",
    (name) => {
      for (const [id, job] of Object.entries(workflow(name).jobs)) {
        if (name === "checks" && ["go-macos", "dns-e2e"].includes(id)) continue;
        const onlyPRs = name === "go-api" || id === "framework-compatibility";
        expect(job["runs-on"]).toBe(
          onlyPRs
            ? "${{ github.event.pull_request.head.repo.full_name == github.repository && vars.CI_RUNNER || 'ubuntu-latest' }}"
            : "${{ (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) && vars.CI_RUNNER || 'ubuntu-latest' }}",
        );
      }
    },
  );
});
