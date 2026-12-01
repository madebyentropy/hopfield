import { execFile } from "node:child_process";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { devNull, tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { afterAll, beforeAll, describe, expect, inject, test } from "vitest";
import * as z from "zod";
import { startFrameworkFixture } from "../../../packages/ts/test/helpers/framework.js";
import {
  findAvailableLoopbackPort,
  requestTestServer,
} from "../../../packages/ts/test/helpers/http-websocket.js";
import { subprocessEnvironment } from "../../../packages/ts/test/helpers/environment.js";

declare module "vitest" {
  export interface ProvidedContext {
    integration: boolean;
  }
}

const execute = promisify(execFile);
const repository = fileURLToPath(new URL("../../../", import.meta.url));
const receiptSchema = z.object({
  files: z.array(z.object({ path: z.string(), status: z.string() })),
  steps: z.array(z.object({ kind: z.string(), status: z.string() })),
});
const sources = {
  vite: `import { defineConfig } from "vite";

// keep the app's own plugins and listener settings
export default defineConfig(() => ({
  plugins: [{ name: "existing-app-plugin" }],
  server: {
    host: "127.0.0.1",
    port: Number(process.env.TNL_FIXTURE_PORT),
    strictPort: false,
    headers: { "X-Onboarding": "kept" },
  },
}));
`,
  next: `// keep the async factory and app options
export default async () => ({
  reactStrictMode: true,
  async headers() {
    return [{ source: "/:path*", headers: [{ key: "X-Onboarding", value: "kept" }] }];
  },
});
`,
};

describe.skipIf(!inject("integration"))("init from ordinary framework configs", () => {
  let directory: string | undefined;
  let binary: string;

  afterAll(async () => {
    if (directory !== undefined) await rm(directory, { recursive: true, force: true });
  });
  beforeAll(async () => {
    directory = await mkdtemp(join(tmpdir(), "tnl-init-cli-"));
    binary = join(directory, "tnl");
    await execute("go", ["build", "-o", binary, "./cmd/tnl"], {
      cwd: repository,
      timeout: 120_000,
    });
  }, 120_000);

  for (const framework of ["vite", "next"] as const) {
    for (const available of [true, false]) {
      test(
        `${framework}: initializes, reruns, and starts ${available ? "with preview registration" : "signed out"}`,
        { timeout: 90_000 },
        async () => {
          const port = await findAvailableLoopbackPort();
          const fixture = await startFrameworkFixture(
            framework,
            framework === "next" ? ["dev", "--port", String(port)] : [],
            { TNL_FIXTURE_PORT: String(port), NEXT_TELEMETRY_DEBUG: "1" },
            available
              ? {}
              : {
                  status: 401,
                  responseBody: JSON.stringify({
                    code: "runtime.authentication_required",
                    message: "sign in",
                  }),
                },
            async (root) => {
              await writeFile(
                join(root, "package.json"),
                JSON.stringify({
                  name: "onboarding-fixture",
                  type: "module",
                  packageManager: "npm@11",
                  scripts: { dev: framework === "next" ? "next dev" : "vite" },
                  devDependencies: { [framework]: "*", "@madebyentropy/tnl": "*" },
                }),
              );
              const config = join(root, `${framework}.config.ts`);
              await writeFile(config, sources[framework]);
              const init = async (...args: string[]) => {
                const output = await execute(
                  binary,
                  ["--no-telemetry", "init", "--service", "api", "--output", "json", ...args],
                  {
                    cwd: root,
                    env: subprocessEnvironment({
                      TNL_STATE_DIR: join(root, "unused-state"),
                      GIT_CEILING_DIRECTORIES: dirname(root),
                      GIT_CONFIG_GLOBAL: devNull,
                      GIT_CONFIG_NOSYSTEM: "1",
                    }),
                    timeout: 15_000,
                  },
                );
                expect(output.stderr).toBe("");
                return receiptSchema.parse(JSON.parse(output.stdout));
              };
              const preview = await init("--dry-run");
              expect(preview.files).toContainEqual({
                path: `${framework}.config.ts`,
                status: "update",
              });
              expect(await readFile(config, "utf8")).toBe(sources[framework]);

              const applied = await init();
              expect(applied.files).toContainEqual({
                path: `${framework}.config.ts`,
                status: "updated",
              });
              expect(applied.steps.filter(({ status }) => status === "outstanding")).toEqual([]);
              const integrated = await readFile(config, "utf8");
              expect(integrated).toContain('service: "api"');
              const repeated = await init();
              expect(repeated.files.every(({ status }) => status === "unchanged")).toBe(true);
              expect(await readFile(config, "utf8")).toBe(integrated);
            },
          );
          await fixture.diagnose(async () => {
            expect(await fixture.request()).toMatchObject({
              path: "/v1/prepare",
              body: { framework, service: "api" },
            });
            if (available) {
              expect(await fixture.request(1)).toMatchObject({
                path: "/v1/register",
                body: { target: `http://127.0.0.1:${port}` },
              });
            }
            const response = await requestTestServer(port, { host: "localhost" });
            expect(response.status).toBe(200);
            expect(response.headers["x-onboarding"]).toBe("kept");
          });
        },
      );
    }
  }
});
