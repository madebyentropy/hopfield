import { expect, it } from "vitest";
import { goWasmTestEnvironment } from "./go-wasm-environment.ts";

it.each([undefined, "", "0", "2", "4", "14"])(
  "isolates the WASM runtime from native GOMAXPROCS=%s",
  (value) => {
    const environment: NodeJS.ProcessEnv = {
      NODE_ENV: "test",
      GOMAXPROCS: value,
      GOFLAGS: "-p=4",
      BINARYEN_CORES: "2",
    };
    expect(goWasmTestEnvironment(environment)).toEqual({ ...environment, GOMAXPROCS: "1" });
    expect(environment.GOMAXPROCS).toBe(value);
  },
);
