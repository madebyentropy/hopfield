import { defineConfig } from "./packages/ts/src/config.ts";

export default defineConfig({
  team: "tnl-dev",
  services: { feedback: { protocol: "http" } },
  deployments: {
    local: {
      targets: {
        feedback: {
          address: "http://127.0.0.1:5174",
          public: true,
          access: { team: true },
        },
      },
    },
  },
});
