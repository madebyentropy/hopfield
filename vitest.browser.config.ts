import { defineConfig } from "vitest/config";

export default defineConfig({
  test: {
    include: [
      "packages/**/*.browser.test.ts",
      "demos/**/*.browser.test.ts",
      "internal/publisher/demo/*.browser.test.ts",
    ],
    testTimeout: 30_000,
    hookTimeout: 30_000,
  },
});
