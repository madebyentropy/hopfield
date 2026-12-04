import { createSignal, onCleanup, Show } from "solid-js";
import { PATH_CHECK, PATH_BYTES, parsePathResult, pathDiagram, type PathResult } from "../path.ts";
import { readJSON } from "../release.ts";
import { request } from "../network.ts";

export default function PathView() {
  const [result, setResult] = createSignal<PathResult>();
  const [checked, setChecked] = createSignal("");
  const [pending, setPending] = createSignal(false);
  const [failed, setFailed] = createSignal(false);
  const lifetime = new AbortController();
  onCleanup(() => lifetime.abort());
  async function check() {
    if (pending()) return;
    setPending(true);
    setFailed(false);
    setResult(undefined);
    try {
      const signal = AbortSignal.any([lifetime.signal, AbortSignal.timeout(6_000)]);
      const challenge = crypto.randomUUID();
      const response = await request(`${PATH_CHECK}?challenge=${challenge}`, { signal });
      const result = parsePathResult(await readJSON(response, PATH_BYTES, signal));
      if (!result || result.path.challenge !== challenge)
        throw new Error("path challenge did not match");
      signal.throwIfAborted();
      setResult(result);
      setChecked(new Date().toLocaleTimeString());
    } catch {
      if (!lifetime.signal.aborted) setFailed(true);
    } finally {
      if (!lifetime.signal.aborted) setPending(false);
    }
  }
  return (
    <div class="path-check">
      <pre aria-label="latest network path">{pathDiagram(result()?.path, result()?.edge)}</pre>
      <button type="button" onClick={() => void check()} disabled={pending()}>
        {pending() ? "checking path…" : "check path"}
      </button>
      <p role="status">
        <Show
          when={result()}
          fallback={
            failed()
              ? "Path check failed. No current path is shown."
              : "Run a fresh request to see its path."
          }
        >
          {(sample) => (
            <>
              Checked at {checked()}: {sample().elapsedMs} ms via {sample().host}.
              {sample().attempts > 1 ? ` Tried ${sample().attempts} hosts.` : ""}
            </>
          )}
        </Show>
      </p>
      <p class="tree-note">
        This check may use a different host than the page or its scripts. RTTs describe transport
        sessions; they are not request times and cannot be added together.
      </p>
    </div>
  );
}
