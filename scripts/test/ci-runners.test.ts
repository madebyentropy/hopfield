import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { parse } from "yaml";
import { z } from "zod";

const stepSchema = z.object({
  name: z.string().optional(),
  uses: z.string().optional(),
  if: z.string().optional(),
  run: z.string().optional(),
  with: z.record(z.string(), z.union([z.string(), z.boolean(), z.number()])).optional(),
});

const workflowSchema = z.object({
  on: z.union([
    z.string().transform((name) => ({ [name]: null })),
    z.array(z.string()).transform((names) => Object.fromEntries(names.map((name) => [name, null]))),
    z.record(z.string(), z.unknown()),
  ]),
  permissions: z.record(z.string(), z.string()),
  jobs: z.record(
    z.string(),
    z.object({
      "runs-on": z.string(),
      if: z.string().optional(),
      env: z.record(z.string(), z.unknown()).optional(),
      steps: z.array(stepSchema).optional(),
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
        const onlyPRs = name === "go-api";
        const selection = ["checks", "integration", "load"].includes(name)
          ? "(inputs.runner || vars.CI_RUNNER)"
          : "vars.CI_RUNNER";
        expect(job["runs-on"]).toBe(
          onlyPRs
            ? "${{ github.event.pull_request.head.repo.full_name == github.repository && vars.CI_RUNNER || 'ubuntu-latest' }}"
            : `\${{ (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository) && ${selection} || 'ubuntu-latest' }}`,
        );
      }
    },
  );

  it.each(["checks", "integration", "load"])(
    "%s scopes manual qualification to an explicit runner choice with a hosted default",
    (name) => {
      expect(workflow(name).on.workflow_dispatch).toMatchObject({
        inputs: {
          runner: {
            type: "choice",
            options: ["ubuntu-latest", "tnl-hub"],
            default: "ubuntu-latest",
          },
        },
      });
    },
  );

  it("keeps extended load opt-in while offering a PR-sized manual canary", () => {
    expect(workflow("load").on.workflow_dispatch).toMatchObject({
      inputs: { canary: { type: "boolean", default: false } },
    });
    expect(workflow("load").jobs["runtime-extended"]?.if).toBe(
      "github.event_name == 'schedule' || (github.event_name == 'workflow_dispatch' && !inputs.canary)",
    );
  });

  it("includes framework compatibility in the manually qualified Checks run", () => {
    expect(workflow("checks").jobs["framework-compatibility"]?.if).toBe(
      "github.event_name == 'pull_request' || github.event_name == 'workflow_dispatch'",
    );
  });

  it("isolates persistent-runner image tags and OCI output by job", () => {
    const container = workflow("checks").jobs.container;
    expect(container?.env?.CI_IMAGE).toBe("tnl:ci-${{ github.run_id }}-${{ github.run_attempt }}");
    const native = container?.steps?.find((step) => step.name === "Build native image");
    expect(native?.with?.tags).toBe("${{ env.CI_IMAGE }}");
    const archive = container?.steps?.find((step) => step.name === "Build multi-platform image");
    expect(archive?.with?.outputs).toBe("type=oci,dest=${{ runner.temp }}/tnl-image.tar");
    const smoke = container?.steps?.find((step) => step.name === "Smoke-test image");
    expect(smoke?.run).not.toContain("tnl:ci");
    expect(smoke?.run).toContain('"$CI_IMAGE"');
    const cleanup = container?.steps?.find((step) => step.name === "Remove this job's image tag");
    expect(cleanup?.if).toBe("always()");
    expect(cleanup?.run).toContain('docker image rm "$CI_IMAGE"');
  });

  it("retains a bounded private BuildKit cache without exporting shared-VM caches", () => {
    const container = workflow("checks").jobs.container;
    const builder = container?.steps?.find((step) => step.name === "Set up Buildx");
    expect(builder?.with?.name).toContain("runner.name");
    expect(builder?.with?.["keep-state"]).toBe("${{ runner.environment == 'self-hosted' }}");
    expect(builder?.with?.["cache-binary"]).toBe("${{ runner.environment == 'github-hosted' }}");
    expect(builder?.with?.cleanup).toBe(true);
    expect(builder?.with?.["driver-opts"]).toBe(
      "${{ runner.environment == 'self-hosted' && 'cpu-quota=400000' || '' }}",
    );
    const policy = container?.steps?.find(
      (step) => step.name === "Bound the persistent builder cache",
    );
    expect(policy?.if).toBe("runner.environment == 'self-hosted'");
    expect(policy?.run).toContain('maxUsedSpace = "4GB"');
    expect(policy?.run).toContain('minFreeSpace = "20GB"');
    for (const step of container?.steps ?? []) {
      if (
        step.uses?.startsWith("actions/cache") ||
        step.name === "Inject container Go build cache"
      ) {
        expect(step.if).toContain("runner.environment == 'github-hosted'");
      }
      if (step.uses?.startsWith("docker/build-push-action")) {
        expect(step.with?.["cache-from"]).toContain("runner.environment == 'github-hosted'");
      }
    }
    const archive = container?.steps?.find((step) => step.name === "Build multi-platform image");
    expect(archive?.with?.["cache-to"]).toContain("runner.environment == 'github-hosted'");
  });

  it("applies the raw WASM thread limit only at execution, not native compilation", () => {
    const task = z
      .object({
        tasks: z.object({
          "test:wasm": z.object({
            env: z.record(z.string(), z.unknown()),
            cmds: z.array(z.string()),
          }),
        }),
      })
      .parse(parse(readFileSync(new URL("../../tasks/go.yml", import.meta.url), "utf8")));
    expect(task.tasks["test:wasm"].env.GOMAXPROCS).toBeUndefined();
    expect(task.tasks["test:wasm"].cmds[0]).toContain('go test -exec="env GOMAXPROCS=1 ');
  });

  it("does not apply hosted-cache pruning to persistent Go caches", () => {
    const pruning = Object.values(workflow("checks").jobs).flatMap((job) =>
      (job.steps ?? []).filter((step) => step.uses === "./.github/actions/prune-go-cache"),
    );
    expect(pruning).toHaveLength(3);
    for (const step of pruning) {
      expect(step.if).toContain("runner.environment == 'github-hosted'");
    }
  });

  it("keeps the runner benchmark manual-only in the intended repository", () => {
    const benchmark = workflow("runner-benchmark");
    expect(Object.keys(benchmark.on)).toEqual(["workflow_dispatch"]);
    expect(benchmark.permissions).toEqual({ contents: "read" });
    expect(benchmark.jobs.benchmark?.["runs-on"]).toBe("tnl-hub");
    expect(benchmark.jobs.benchmark?.if).toBe(
      "github.repository == 'madebyentropy/tnl' && github.event_name == 'workflow_dispatch'",
    );
  });

  it("uses private persistent caches instead of restoring hosted archives into the shared VM", () => {
    const action = z
      .object({ runs: z.object({ steps: z.array(stepSchema) }) })
      .parse(
        parse(
          readFileSync(new URL("../../.github/actions/setup/action.yml", import.meta.url), "utf8"),
        ),
      );
    const steps = action.runs.steps;
    const mise = steps.find((step) => step.name === "Install tools from mise.toml");
    expect(mise?.with?.cache).toBe("${{ runner.environment == 'github-hosted' }}");
    const caches = steps.filter((step) => step.uses?.startsWith("actions/cache"));
    expect(caches.length).toBe(6);
    for (const step of caches) {
      expect(step.if).toContain("runner.environment == 'github-hosted'");
      if (step.uses?.startsWith("actions/cache/save") || step.uses?.startsWith("actions/cache@")) {
        expect(step.if).toContain("github.event_name == 'push'");
        expect(step.if).toContain("github.ref == 'refs/heads/main'");
      }
    }
    expect(steps.find((step) => step.name === "Download and verify Go modules")?.if).toBe(
      "inputs.go-cache != ''",
    );
  });

  it("bounds Go, Vitest, and Rust workers only on self-hosted runners", () => {
    const action = z
      .object({
        inputs: z.record(z.string(), z.unknown()),
        runs: z.object({ steps: z.array(stepSchema) }),
      })
      .parse(
        parse(
          readFileSync(new URL("../../.github/actions/setup/action.yml", import.meta.url), "utf8"),
        ),
      );
    const budget = action.runs.steps.find((step) => step.name === "Limit shared-runner workers");
    expect(action.inputs.workers).toMatchObject({ default: "2" });
    expect(action.inputs["go-workers"]).toMatchObject({ default: "4" });
    expect(budget?.if).toBe("runner.environment == 'self-hosted'");
    for (const variable of [
      "GOMAXPROCS",
      "GOFLAGS",
      "VITEST_MAX_WORKERS",
      "RAYON_NUM_THREADS",
      "BINARYEN_CORES",
    ]) {
      expect(budget?.run).toContain(`echo "${variable}=`);
    }
    expect(budget?.run).toContain('echo "GOMAXPROCS=$GO_WORKERS"');
    expect(budget?.run).toContain('echo "VITEST_MAX_WORKERS=$WORKERS"');
  });
});
