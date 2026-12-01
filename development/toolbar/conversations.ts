export type Conversation = {
  id: string;
  title: string;
  question: string;
  answer: string;
  turns?: { question: string; answer: string }[];
  followup: string;
};

export const defaultConversationId = "goroutines";

// trusted sample markup; user messages are always rendered with textContent.
export const conversations: Conversation[] = [
  {
    id: defaultConversationId,
    title: "Debugging a goroutine leak",
    question:
      "My Go service slowly climbs from 40 to about 2,000 goroutines after a few hours. Memory grows too. Where would you start?",
    answer: `
      <p>Start with a goroutine profile while the count is high. Look for lots of goroutines
      blocked at the <strong>same line</strong> — that is usually more useful than the count itself.</p>
      <h2>1. Compare two profiles</h2>
      <p>If you already expose <code>net/http/pprof</code> on a private debug listener, capture a
      profile now and another after some traffic:</p>
      <pre><code>curl 'http://localhost:6060/debug/pprof/goroutine?debug=2' \\
  &gt; goroutines.txt</code></pre>
      <p>Keep that listener local or behind authentication. It should not be a public endpoint.</p>
      <h2>2. Follow the blocked operation</h2>
      <div class="table-scroll"><table>
        <thead><tr><th>Stack shows</th><th>Check for</th></tr></thead>
        <tbody>
          <tr><td>Channel send</td><td>A consumer that returned early</td></tr>
          <tr><td>Channel receive</td><td>A producer that never closes or cancels</td></tr>
          <tr><td>Network I/O</td><td>A missing deadline or request context</td></tr>
        </tbody>
      </table></div>
      <h2>3. Give every worker a way to stop</h2>
      <p>A worker sending results needs to handle the caller going away:</p>
      <pre><code>select {
case results &lt;- result:
case &lt;-ctx.Done():
    return
}</code></pre>
      <p>The owner should cancel <em>and wait</em> for its workers before returning.
      Cancellation alone does not tell you they have exited.</p>
      <p>Can you share one of the repeated stacks?</p>`,
    turns: [
      {
        question:
          "Almost all of them are stuck at results <- item. It's a fan-out search, and the handler returns as soon as one worker finds a match.",
        answer: `
          <p>That fits. Once the handler returns, nobody receives from <code>results</code>.
          The remaining workers can stay blocked on their sends indefinitely.</p>
          <p>Give the whole search a child context. Cancel it when you have a match, and
          make both the lookup and the result delivery observe that context.</p>
          <pre><code>ctx, cancel := context.WithCancel(request.Context())
defer cancel()

// inside each worker
item, err := lookup(ctx, query)
if err != nil {
    return
}

select {
case results &lt;- item:
case &lt;-ctx.Done():
    return
}</code></pre>
          <p>The owner also needs to join the workers. On an early return, cancel
          <em>before</em> waiting; otherwise the workers may still be waiting for a
          receiver that has already left.</p>
          <h2>Check the lookup itself</h2>
          <p>A cancellable send cannot fix a lookup stuck in an unrelated network call.
          Pass the context into that call and set appropriate connection and request
          deadlines. Every blocking step needs an exit path.</p>`,
      },
      {
        question: "Could I just make the result channel buffered? There are only eight workers.",
        answer: `
          <p>A buffer of eight can let eight one-shot workers finish their sends, but
          that relies on a very specific contract: <strong>each worker sends at most
          one result</strong>.</p>
          <p>If a worker starts emitting multiple results later, the leak comes back.
          A buffer also does not stop the searches you no longer need.</p>
          <ul>
            <li>Use cancellation to tell the remaining workers their work is no longer needed.</li>
            <li>Use a buffer when it fits the delivery contract, not as a substitute for shutdown.</li>
            <li>Keep a join so the caller knows the workers have actually stopped.</li>
          </ul>
          <p>Also remember that <code>select</code> does not prioritize cancellation.
          If the send and <code>ctx.Done()</code> are both ready, either can win. Your
          receiver should tolerate a result arriving as cancellation begins.</p>`,
      },
      {
        question:
          "That fixed the profile locally. What's a small regression test so we don't bring it back?",
        answer: `
          <p>Exercise the case where no receiver will ever read the result. Cancel the
          operation, then assert that its worker exits.</p>
          <pre><code>func TestCanceledSendExits(t *testing.T) {
    ctx, cancel := context.WithCancel(context.Background())
    defer cancel()

    results := make(chan int)
    done := make(chan struct{})
    go func() {
        defer close(done)
        select {
        case results &lt;- 42:
        case &lt;-ctx.Done():
        }
    }()

    cancel()
    select {
    case &lt;-done:
    case &lt;-time.After(time.Second):
        t.Fatal("worker did not exit after cancellation")
    }
}</code></pre>
          <p>In your real test, call the search implementation rather than duplicating
          its worker. Have the fake lookup expose a channel when it starts, then let
          one worker succeed while the others wait for cancellation.</p>
          <p>The deadline is only a failure bound, not a synchronization delay.
          You do not need a sleep or an exact global goroutine count.</p>`,
      },
    ],
    followup: `
      <p>If those stacks end at a channel send, check whether the receiver can return before
      the sender finishes. A larger buffer can hide the problem without fixing it.</p>
      <p>Pass the caller's context into the worker, select on <code>ctx.Done()</code> at the
      send, and have the owner wait for the worker to exit. Then repeat the workload and
      compare the goroutine profiles.</p>`,
  },
  {
    id: "shutdown",
    title: "Graceful HTTP server shutdown",
    question: "How do I let in-flight HTTP requests finish when my Go service gets SIGTERM?",
    answer: `
      <p>Stop accepting new requests with <code>Server.Shutdown</code>, then wait for it to
      finish. Give shutdown its own deadline — not the signal context that was just canceled.</p>
      <pre><code>ctx, cancel := context.WithTimeout(
    context.Background(), 10*time.Second,
)
defer cancel()

if err := srv.Shutdown(ctx); err != nil {
    log.Printf("graceful shutdown: %v", err)
    if err := srv.Close(); err != nil {
        log.Printf("close server: %v", err)
    }
}</code></pre>
      <p>Keep the process alive until this returns. <code>ListenAndServe</code> returns
      <code>http.ErrServerClosed</code> as soon as shutdown begins, not when draining finishes.</p>
      <h2>What about background workers?</h2>
      <p>They need their own cancellation and join. Also track hijacked connections, such as
      WebSockets: <code>Shutdown</code> does not wait for them.</p>`,
    turns: [
      {
        question:
          "We're running in Kubernetes with a 30-second termination grace period. Should I give Shutdown all 30 seconds?",
        answer: `
          <p>Leave some room around it. The grace period is the budget for the
          <strong>whole process</strong>, not just the HTTP server.</p>
          <h2>A reasonable shutdown order</h2>
          <ol>
            <li>Mark the instance as not ready and stop accepting new background work.</li>
            <li>Drain HTTP requests with a bounded deadline.</li>
            <li>Cancel and join the remaining application workers.</li>
            <li>Close shared resources such as the database pool.</li>
          </ol>
          <p>For example, a 20-second HTTP drain leaves ten seconds for routing changes
          and final cleanup. That is a starting point to measure, not a universal split.</p>
          <p>Do not close the database pool as soon as you receive SIGTERM.
          In-flight handlers may still need it to finish their requests.</p>
          <h2>Watch the serving loop</h2>
          <p>If the main goroutine only waits for <code>ListenAndServe</code>, it can
          exit while another goroutine is still running <code>Shutdown</code>. Make
          the process owner wait for both serving and cleanup to finish.</p>`,
      },
      {
        question:
          "What happens if one request takes longer than the shutdown deadline? Does Shutdown kill it?",
        answer: `
          <p>No. When the deadline expires, <code>Shutdown</code> returns an error,
          but it does not forcibly close every active connection.</p>
          <p>You can call <code>Server.Close</code> as the forced-close fallback.
          Your handlers still need to cooperate with request cancellation, especially
          when they are waiting on database queries or downstream HTTP calls.</p>
          <pre><code>if err := srv.Shutdown(drainCtx); err != nil {
    log.Printf("drain deadline reached: %v", err)
    if err := srv.Close(); err != nil {
        log.Printf("force close: %v", err)
    }
}</code></pre>
          <p>Closing a connection is not proof that arbitrary handler code has stopped.
          Keep expensive work bounded and join application-owned workers separately.</p>
          <h2>Test the two paths separately</h2>
          <ul>
            <li>For a clean drain, let a blocked handler finish and assert its response arrives.</li>
            <li>For the deadline path, keep the handler blocked until its context is canceled.</li>
            <li>In both cases, verify the process owner waits for cleanup before returning.</li>
          </ul>
          <p>Use channels to observe when the handler starts and exits. That makes
          the test independent of how quickly the machine schedules it.</p>`,
      },
    ],
    followup: `<p>Test this with a handler blocked on a channel. Begin shutdown, verify new
      connections are refused, then release the handler and check that shutdown returns.
      Use channels to coordinate the test rather than sleeping.</p>`,
  },
  {
    id: "postgres",
    title: "Sizing a PostgreSQL pool",
    question:
      "I'm using database/sql with PostgreSQL. Should I set MaxOpenConns to 100 for every instance?",
    answer: `
      <p>Not by default. The pool limit applies to <strong>each process</strong>, so ten
      instances with a limit of 100 can ask PostgreSQL for 1,000 connections.</p>
      <h2>Start with a connection budget</h2>
      <p>Subtract connections reserved for administration and other clients, then divide the
      remaining budget by your maximum instance count. Leave headroom for rolling deploys.</p>
      <pre><code>// example starting point, not a universal default
db.SetMaxOpenConns(10)
db.SetMaxIdleConns(5)
db.SetConnMaxIdleTime(5 * time.Minute)</code></pre>
      <p>Watch <code>db.Stats()</code>: <code>InUse</code>, <code>WaitCount</code>, and
      <code>WaitDuration</code>. Compare their changes over time with query latency and
      database CPU before raising the limit.</p>`,
    turns: [
      {
        question:
          "The database allows 100 connections. We have six app instances, but a rolling deploy can briefly take that to eight. What would you start with?",
        answer: `
          <p>Budget for the eight-instance overlap, not just the usual six.</p>
          <p>If you reserve 20 connections for administration, migrations, and other
          clients, you have 80 left for the application. Dividing by eight gives a
          ceiling of ten connections per instance.</p>
          <pre><code>// eight instances can use at most 64 connections
db.SetMaxOpenConns(8)
db.SetMaxIdleConns(4)
db.SetConnMaxIdleTime(5 * time.Minute)</code></pre>
          <p>Starting at eight gives you some headroom within that budget. Whether it
          is enough depends on query duration and how much database work each request does.</p>
          <p>Make sure any job workers using a separate pool are counted too.
          Two pools in one process still consume two connection budgets.</p>`,
      },
      {
        question:
          "WaitCount keeps increasing after that change, but request latency seems fine. Is that automatically bad?",
        answer: `
          <p>Not automatically. <code>WaitCount</code> is cumulative. A rising total
          only tells you that some callers have waited since the process started.</p>
          <p>Compare changes over the same measurement interval:</p>
          <ul>
            <li>How many requests arrived?</li>
            <li>How much did <code>WaitCount</code> increase?</li>
            <li>How much did <code>WaitDuration</code> increase?</li>
            <li>Did request latency or timeout rates change?</li>
          </ul>
          <pre><code>stats := db.Stats()
log.Printf("pool open=%d in_use=%d idle=%d waits=%d",
    stats.OpenConnections,
    stats.InUse,
    stats.Idle,
    stats.WaitCount,
)</code></pre>
          <p>A short queue can be healthier than sending more simultaneous queries
          to an already busy database. Raise the limit only when the extra concurrency
          improves the workload without overloading PostgreSQL.</p>
          <p>Also check for transactions or result rows held open longer than needed.
          A small pool makes those ownership bugs much easier to notice.</p>`,
      },
    ],
    followup: `<p>Measure the pool under representative load. If callers wait while the
      database has spare capacity, a small increase may help. If slow queries already
      saturate the database, more connections will usually add contention.</p>`,
  },
  {
    id: "tests",
    title: "Table-driven handler tests",
    question: "Can you show a small table-driven test for a Go HTTP handler?",
    answer: `
      <p>Use <code>httptest.NewRequest</code> and <code>httptest.NewRecorder</code> to call
      the handler without opening a listener. Assuming <code>handler</code> serves
      <code>GET /health</code>:</p>
      <pre><code>func TestHandler(t *testing.T) {
    cases := []struct {
        name string
        path string
        want int
    }{
        {"health", "/health", http.StatusOK},
        {"missing", "/missing", http.StatusNotFound},
    }

    for _, tc := range cases {
        t.Run(tc.name, func(t *testing.T) {
            req := httptest.NewRequest("GET", tc.path, nil)
            rec := httptest.NewRecorder()
            handler.ServeHTTP(rec, req)

            if rec.Code != tc.want {
                t.Fatalf("status = %d, want %d", rec.Code, tc.want)
            }
        })
    }
}</code></pre>
      <p>Add body and header assertions where they are part of the contract.
      Use a real test server only when you need to exercise the network boundary.</p>`,
    followup: `<p>For JSON responses, decode the body into a small struct and compare the
      fields that matter. That keeps the test independent of JSON whitespace and key order.
      Add separate cases for malformed input and authorization failures.</p>`,
  },
  {
    id: "context",
    title: "Understanding context.Canceled",
    question:
      "Our logs are full of context.Canceled errors. Does that always mean something is broken?",
    answer: `
      <p>No. It means something canceled the context. For an HTTP handler, that often means
      the client disconnected or the request was canceled.</p>
      <pre><code>if errors.Is(err, context.Canceled) {
    // check who canceled the operation
}</code></pre>
      <h2>Separate expected exits from failures</h2>
      <ul>
        <li>A client going away is usually an expected request outcome.</li>
        <li>A deadline expiring may point to a slow dependency or an unrealistic timeout.</li>
        <li>A worker canceling too early can still be a lifecycle bug.</li>
      </ul>
      <p>Record the operation and its cancellation source where you know them. Do not
      suppress every error that matches cancellation: a joined error can contain both
      <code>context.Canceled</code> and a real failure.</p>`,
    followup: `<p>Start at the code that creates and cancels the context. Check whether the
      caller owns its lifetime, whether its deadline is reasonable, and whether all
      workers have been joined before the owner returns.</p>`,
  },
];
