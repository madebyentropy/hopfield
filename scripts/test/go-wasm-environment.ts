export function goWasmTestEnvironment(environment: NodeJS.ProcessEnv): NodeJS.ProcessEnv {
  // js/wasm cannot create OS threads; native compiler budgets must not reach this runtime.
  return { ...environment, GOMAXPROCS: "1" };
}
