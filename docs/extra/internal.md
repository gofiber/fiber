---
title: 🏗️ Internal Architecture
description: >-
  Learn about the internal architecture of Fiber, including the overall structure, request handling flow, routing, and path parsing.
sidebar_position: 3
---
## Overall Architecture

Fiber is built around the **App** struct. It configures the server, manages a pool of Contexts (either our default implementation, **DefaultCtx**, or a user-supplied **CustomCtx**), and holds the router stack with all registered routes and groups. The App also contains mount fields for sub-applications, and hooks that let developers run custom code at key stages (e.g. when registering routes or starting the server).

```mermaid
flowchart TD
    A[App]
    B["Configuration (Config)"]
    C[Context Pool]
    D["DefaultCtx \/ CustomCtx"]
    E[Router Stack]
    F["Groups & Routes"]
    G["MountFields (Sub‑Apps)"]
    H[Hooks]

    A --> B
    A --> C
    C --> D
    A --> E
    E --> F
    A --> G
    A --> H
```

### Explanation

- App: The central object that bootstraps and runs the Fiber server.
- Configuration (Config): Contains settings for body limits, timeouts, TLS options, routing behavior (e.g. case-sensitivity, strict routing), and more.
- Context Pool: A synchronized pool from which Contexts are acquired per request. This design minimizes allocations by recycling DefaultCtx (or CustomCtx) instances.
- Router Stack: Organizes all registered routes. It is later processed into a tree structure for fast route-matching.
- MountFields: Support for mounting sub-applications so that large APIs can be segmented into independent routers.
- Hooks: Allow for custom behavior at critical points (e.g., on route registration, route naming, on listen, on shutdown, etc.).

## Request Processing Flow

Fiber's request processing is designed for performance and minimal overhead. When an HTTP request is received by the underlying fasthttp server, the flow is as follows:

1. Request Arrival: The fasthttp server receives the HTTP request.
2. Context Acquisition: The App calls AcquireCtx() to fetch a Context from the pool.
3. Context Reset: The acquired Context is reset (via DefaultCtx.Reset()) with the new request's data.
4. Request Handling: The request handler (default or custom) is invoked.
5. Route Matching: The framework uses the next() function to traverse the pre-built route tree and find a matching route based on the URL and HTTP method.
6. Middleware Chain Execution: The matched route's handler chain is executed in sequence.
7. Error Handling (if required): Any errors encountered trigger the registered error handler.
8. Response Generation: The response is sent back to the client.
9. Context Release: Finally, the Context is cleaned up and returned to the pool.

```mermaid
flowchart LR
    R["HTTP Request (fasthttp)"]
    A["App.Handler()<br/>(default or custom request handler)"]
    C["Acquire Context<br/>(from Pool)"]
    X["Reset Context<br/>(DefaultCtx.Reset())"]
    N["Route Matching<br/>(next())"]
    M["Handler Chain Execution"]
    EH["Error Handling<br/>(if needed)"]
    S["HTTP Response"]
    RC["Release Context<br/>(to Pool)"]

    R --> A
    A --> C
    C --> X
    X --> N
    N --> M
    M --> EH
    EH --> S
    S --> RC
```

### Additional Note

Fiber minimizes memory allocations by reusing Context objects and uses an optimized route-matching algorithm to rapidly determine the correct handler chain.

## Routing & Path Parsing

You register routes with helper methods (e.g. Get(), Post()) or by creating groups and sub-routers. Internally, the route pattern is parsed by the parseRoute() function. This function decomposes the route string into segments:

- Constant Segments: Fixed parts of the path (e.g. /api).
- Parameter Segments: Dynamic parts that begin with a colon. For example, a route may be defined as:
  /api/\:userId&lt;int&gt;
  Here, the segment \:userId&lt;int&gt; is a parameter segment with a type constraint (an integer).
- Constraints: Constraints (such as int, bool, datetime, or even regular expressions) are extracted from the parameter part and stored in the route's metadata for validation at runtime.

```mermaid
flowchart TD
    P["Route Pattern String<br/>(e.g., '/api/\\:userId\\&lt;int&gt;')"]
    PA["parseRoute()"]
    RP[routeParser]
    RS["routeSegment(s)"]
    C["Constraints<br/>(e.g., int, datetime, regex)"]
    PARAM[Extracted Parameter Names]

    P --> PA
    PA --> RP
    RP --> RS
    RS --> C
    RP --> PARAM
```

### Explanation

- parseRoute(): Takes a route string and returns a routeParser struct that includes a list of routeSegment objects.
- routeSegment: Represents a portion of the route. If it is a parameter segment, it may include constraints that determine the allowed format (for example, requiring that a parameter is an integer).
- Extracted Parameter Names: These are later used to populate the request's Context with the actual values parsed from the URL.

## Route Matching and Parameter Extraction

When a request is processed, Fiber uses its pre-computed route tree to efficiently match the incoming URL against registered routes.

1. Normalization: The request path is normalized as [RFC 3986 Section 6.2.2](https://www.rfc-editor.org/rfc/rfc3986#section-6.2.2) describes (percent-encoded unreserved characters are decoded and dot segments are removed). The "detection path" that routes are matched against is that path in lowercase unless `CaseSensitive` is set, with trailing slashes trimmed unless `StrictRouting` is set. The positions of its `/` bytes are recorded along the way.
2. Tree Lookup: The HTTP method and the first three bytes of the detection path select the group of routes that can match. The lookup is made once per request, however many middleware it passes through.
3. Candidate Filtering: Before a route's segments are walked, cheap precomputed checks discard most candidates. A group of eight routes or more is listed by the path segment that tells most of them apart, if one does, which may be behind parameters (`issues` in `/repos/:owner/:repo/issues`), so only the routes with the segment of the path, or a parameter in its place, are considered. The first two endpoints of such a group, often a resource and its items (`/users` and `/users/:id`), are compared ahead of that by their leading constant and number of `/` bytes alone. A signature of one word per route then rules out those that do not fit the number of `/` bytes or a second segment. Routes that start a segment with a constant ahead of a parameter (`img-` in `/files/img-:id`) are listed by the first bytes of that constant. The leading bytes of the path are compared against the route's first constant as well. Each middleware resumes where the one before it stopped, so a request goes through a list once.
4. Matching: Constant segments are compared exactly, while parameter segments extract dynamic values. A parameter that ends at a `/` takes its end from the recorded positions.
5. Constraint Validation: Extracted parameter values are validated against any defined constraints.

```mermaid
flowchart TD
    A["Incoming Request URL<br/>(e.g., '/api/john')"]
    B["Normalize Path<br/>(RFC 3986, case fold, trim trailing slashes)"]
    C["Detection Path"]
    D["Look Up Route Group<br/>(method, first 3 bytes)"]
    D2["Filter Candidates<br/>(path segments, slash count, leading bytes)"]
    E["Match Constant Segments"]
    F["Identify Parameter Segments<br/>(e.g., ':userId')"]
    G["Extract Parameter Values"]
    H["Validate Constraints<br/>(e.g., 'int', 'datetime', 'regex')"]
    I["Route Found"]

    A --> B
    B --> C
    C --> D
    D --> D2
    D2 --> E
    E --> F
    F --> G
    G --> H
    H --> I
```

### Insight

Grouping the routes in advance keeps the number of comparisons low, and dynamic segments allow flexible URL structures with validation at runtime.

## Middleware Chain Execution

Once a matching route is found, Fiber executes the chain of middleware and route handlers sequentially. The process is as follows:

1. Initial Handler Execution: The first handler of the matched route is invoked.
2. Calling Next(): Each handler calls Ctx.Next() to pass control to the next handler in the chain.
3. Termination: When no further handlers remain, the chain terminates and the response is sent.

```mermaid
flowchart TD
    A[Matched Route]
    B[Handler 1]
    C[Handler 2]
    D[Handler 3]
    E[Response Generation]

    A --> B
    B -- "Calls C via Next()" --> C
    C -- "Calls D via Next()" --> D
    D -- "No Next() available" --> E
```

### Explanation

- Each handler in the chain can perform operations (e.g. authentication, logging, transformation) before calling Next() to forward control.
- If an error occurs or a handler does not call Next(), the chain may be terminated early, and an error handler may be invoked.

### Observations

Middleware are executed in the order they are registered.

## Sub-Application Mounting & Grouping

Fiber can mount sub-applications (or sub-routers) under specific path prefixes. Mounting works as follows:

1. Defining a Mount Point: A parent application (or group) calls `Use` with a sub-app, which triggers the internal mount path logic.
2. Merging Mount Fields: The sub-app's mount fields are updated with the prefix of the parent, and its routes are integrated into the parent's routing structure.
3. Processing Sub-App Routes: During startup, the parent app collects routes from mounted sub-apps and builds a unified route tree.

```mermaid
flowchart TD
    A[Parent App]
    B["Sub-App (Mounted)"]
    C["Define Mount Point<br/>(e.g. \'/admin\')"]
    D["Update MountFields<br/>(assign mount path)"]
    E["Merge Sub-App Routes<br/>(append to Router Stack)"]
    F[Generate Unified Route Tree]

    A --> C
    C --> B
    B --> D
    D --> E
    E --> F
```

### Impact

Large APIs can be broken down into smaller, maintainable modules that still benefit from Fiber's optimized routing and request handling.

## Route Tree Building

Fiber builds a route tree to optimize route matching. This involves grouping the routes of each HTTP method based on a prefix (the first three characters) to reduce the number of comparisons during a request.

1. Iterating Over the Router Stack: Each registered route is examined.
2. Computing the Tree Key: A key is computed from the route's normalized path (e.g. the first 3 characters).
3. Grouping Routes: Routes are added to the appropriate branch of the tree.
4. Ordering: Within each group, routes keep their registration order (routes without a prefix key are added to every group at their original position), so the first registered route that matches wins.
5. Filtering: Each larger group gets a filter for the candidates of a request, built from the segments in which its routes differ. Methods whose groups hold the same patterns, as `GET` and `HEAD` mostly do, share one.

```mermaid
flowchart TD
    A["Router Stack<br/>(All Registered Routes)"]
    B["Compute Tree Key<br/>(e.g. first 3 characters)"]
    C["Group Routes by Key"]
    D["Merge Global Routes<br/>(key \'\' for global matches)"]
    E[Keep Registration Order within Groups]
    G["Build Filters<br/>(larger groups)"]
    F[Optimized Route Tree]

    A --> B
    B --> C
    C --> D
    D --> E
    E --> G
    G --> F
```

### Explanation

- Building a route tree is an optimization step that reduces the matching overhead by limiting the search space to a subset of routes that share a common prefix.
- The tree is rebuilt whenever new routes are registered, so matching always uses the latest routing configuration.

## Context Lifecycle Management

Fiber minimizes allocations by pooling Context objects. The lifecycle of a Context is as follows:

1. Acquisition: When a new HTTP request arrives, a Context is retrieved from the pool via `App.AcquireCtx()`.
2. Reset: The acquired Context is reset with the current `fasthttp.RequestCtx` to clear previous data and initialize new request-specific values.
3. Processing: The Context is passed along the middleware and handler chain.
4. Release: After processing the request (or when an error occurs), the Context is released back to the pool via `App.ReleaseCtx()`, making it available for reuse.

```mermaid
flowchart TD
    A["HTTP Request<br/>(fasthttp)"]
    B["Acquire Context<br/>(App.AcquireCtx())"]
    C["Reset Context<br/>(DefaultCtx.Reset())"]
    D["Process Request<br/>(Handlers & Middleware)"]
    E["Error Handling<br/>(if needed)"]
    F["Release Context<br/>(App.ReleaseCtx())"]

    A --> B
    B --> C
    C --> D
    D --> E
    E --> F
```

### Key Benefit

Reusing Context objects significantly reduces garbage collection overhead, so Fiber stays fast and memory-efficient under heavy load.

## Preforking Mechanism

To take full advantage of multi-core systems, Fiber offers a prefork mode. In this mode, the master process spawns several child processes that listen on the same port. On Linux, this is typically done with `SO_REUSEPORT`; on Windows, Fiber falls back to a `SO_REUSEADDR`-based behavior that does not provide identical kernel-level load-distribution semantics.

```mermaid
flowchart LR
    M["Master Process (App)"]
    C[Child Processes]
    GOMAX["Set GOMAXPROCS(1)"]
    REQ[Handle HTTP Requests]
    WM["watchMaster()"]

    M -->|Spawns| C
    C --> GOMAX
    C -->|Processes| REQ
    C --> WM
```

### Explanation

- Master Process: The main process determines the number of available CPU cores and spawns that many child processes.
- Child Processes: Each child sets GOMAXPROCS(1) to run on a single CPU core and listens on the shared port.
- watchMaster(): Each child process runs a watchdog routine to monitor the master process; if the master is gone, the child exits at once.

### Detailed Preforking Workflow

Fiber's prefork mode uses OS-level mechanisms to let multiple processes listen on the same port:

1. Master Process Spawning: The master process detects the number of CPU cores and spawns that many child processes.
2. Child Process Initialization: Each child process sets GOMAXPROCS(1) so that it runs on a single core.
3. Binding to Port:
   - Linux: child processes use `SO_REUSEPORT` (for example through reuseport helpers) so multiple workers can bind the same address/port with kernel-level distribution.
   - Windows: Fiber uses a `SO_REUSEADDR` fallback path; behavior is platform-dependent and should not be treated as equivalent to Linux `SO_REUSEPORT`.
4. Parent Monitoring: Each child runs a watchdog function (watchMaster()) to monitor the master process; if the master terminates, children exit.
5. Request Handling: Each child independently handles incoming HTTP requests.
6. Shutdown: The master holds a pipe to each child and tells it through the pipe to shut down, so that a child can finish its requests even if only the master got a signal. See [Prefork](../api/fiber.md#prefork).

```mermaid
flowchart TD
    A[Master Process]
    B[Determine CPU Cores]
    C[Spawn Child Processes]
    D["Child Process Initialization<br/>(GOMAXPROCS(1))"]
    E["Bind to Port<br/>(reuseport)"]
    F["Run watchMaster()<br/>(Monitor Parent)"]
    G[Handle HTTP Requests]

    A --> B
    B --> C
    C --> D
    D --> E
    E --> F
    F --> G
```

#### Explanation

- Preforking improves performance by allowing multiple processes to handle requests concurrently.
- Linux `SO_REUSEPORT` and Windows fallback behavior are functionally different; do not assume identical security or scheduling characteristics across operating systems.
- The watchdog routine in each child makes it exit if the master process is no longer running.

### Security Considerations

Prefork intentionally relaxes strict single-owner assumptions on a listening socket. In multi-tenant or shared-host environments, a local co-resident attacker with sufficient local privileges may attempt to bind to the same address/port and compete for or observe traffic, depending on OS behavior, account boundaries, and deployment configuration.

- Privilege and user-boundary assumptions: Prefork is safest when all participating workers run under the same dedicated service identity and within an isolated trust boundary.
- Linux vs Windows behavior: Linux `SO_REUSEPORT` provides explicit multi-listener semantics; Windows fallback behavior differs and should be evaluated carefully before enabling prefork in sensitive environments.
- Strict ownership requirement: If you require strict single-owner port semantics, run Fiber **without** prefork.
- Hardening guidance: Prefer a dedicated service user, strong container/VM isolation, and avoid shared host namespaces between unrelated workloads.

## Redirection & Flash Messages

Fiber's redirection mechanism is implemented by the Redirect struct. Besides setting a new location, it can pass flash messages and old input data along in a special cookie.

```mermaid
flowchart LR
    R[Redirect Struct]
    RP[redirectPool]
    FM["Flash Messages \/ Old Inputs"]
    M["Methods:<br/>To(), Route(), Back()"]
    LH[Set Location Header]
    CK["Flash Cookie<br/>(fiber\_flash)"]

    R -->|Acquired from| RP
    R --> FM
    R --> M
    M --> LH
    FM -->|Serialized| CK
```

### Explanation

- Redirect Struct: Retrieved from a pool (to minimize allocations), it stores redirection settings such as the HTTP status code (defaulting to 303 See Other) and any flash messages.
- Flash Messages & Old Inputs: These are collected via methods like With() or WithInput() and then serialized and stored in a cookie named fiber_flash.
- Redirection Methods: The To(), Route(), and Back() methods determine the target URL and set the Location header accordingly.

### Flash Message Handling in Redirection

When performing redirections, Fiber can send flash messages or preserve old input data. This process involves:

1. Collecting Flash Data: When a redirect is initiated, developers can add flash messages via Redirect.With() or old input data via Redirect.WithInput().
2. Serialization: The flash messages and input data are serialized (using a fast marshaling method) into a byte sequence.
3. Setting a Cookie: The serialized data is stored in a special cookie (named fiber_flash) that will be sent to the client. The cookie is set `HttpOnly`, so the payload stays out of `document.cookie`. It is `Secure` only when the request that produced it arrived over TLS: a redirect that starts on plain HTTP sets a cookie without that attribute, which the browser will send over HTTP as well. It is hex-encoded rather than encrypted or signed, so treat everything in it as visible to the client.
4. Retrieval & Clearing: On the subsequent request, the flash data is read from the cookie, deserialized, and then cleared. The cookie is expired on every read, including when the stored value fails to decode, so a malformed payload is not re-parsed on later requests. It is read again when a handler asks for messages and middleware has changed or removed it by then, as `encryptcookie` does.

```mermaid
flowchart TD
    A[Initiate Redirect]
    B["Add Flash Messages<br/>(With(), WithInput())"]
    C[Serialize Flash Data]
    D["Set Flash Cookie<br/>(\'fiber\_flash\')"]
    E[Client Receives Redirect]
    F[Next Request Reads Flash Cookie]
    G["Deserialize & Clear Flash Data"]

    A --> B
    B --> C
    C --> D
    D --> E
    E --> F
    F --> G
```

#### Explanation

- Flash messages provide a way to pass transient data (such as notifications or error messages) to the next request after a redirect.
- The data is stored temporarily in a cookie, which is then read and cleared upon processing the next request.
- This mechanism supports post-redirect-get patterns.

## Hooks, Error Handling & Context Lifecycle

### Hooks

Fiber's hooks run custom functions at these moments:

- OnRoute: Called when a route is registered.
- OnName: Invoked when a route is assigned a name.
- OnGroup: Triggered when a group is created.
- OnGroupName: Invoked when a group is assigned a name.
- OnListen: Runs when the server starts listening.
- OnPreStartupMessage: Runs before the startup message is printed and can customize it.
- OnPostStartupMessage: Runs after the startup message is printed or skipped.
- OnPreShutdown: Runs before the application shuts down.
- OnPostShutdown: Runs after shutdown and receives the shutdown result.
- OnFork: Invoked when a child process is forked.
- OnMount: Used when a sub-application is mounted.

```mermaid
flowchart TD
    H[Hooks]
    OR[OnRoute]
    ON[OnName]
    OG[OnGroup]
    OGN[OnGroupName]
    OL[OnListen]
    PreStartup[OnPreStartupMessage]
    PostStartup[OnPostStartupMessage]
    OPRS[OnPreShutdown]
    OPOS[OnPostShutdown]
    OF[OnFork]
    OM[OnMount]

    H --> OR
    H --> ON
    H --> OG
    H --> OGN
    H --> OL
    H --> PreStartup
    H --> PostStartup
    H --> OPRS
    H --> OPOS
    H --> OF
    H --> OM
```

#### Explanation

- Hooks provide extension points for developers and maintainers to inject custom logic without modifying the core Fiber code.
- They are executed at various stages (for example, every time a new route is registered, the OnRoute hooks are executed to allow for logging, validation, or transformation of the route).

### Error Handling & Context Lifecycle

Fiber's DefaultCtx (or CustomCtx) represents the per-request context. The lifecycle is as follows:

- Acquire: A Context is obtained from the pool at the beginning of a request.
- Processing: The context is passed along to the route handlers and middleware.
- Error Handling: If an error occurs (e.g., route not found, method not allowed, or a panic that the [Recover](../middleware/recover.md) middleware turned into an error), Fiber calls the registered error handler. Errors such as ErrMethodNotAllowed or ErrNotFound are generated as needed.
- Release: Once the request is processed, the Context is released back into the pool for reuse.

```mermaid
flowchart LR
    AC["Acquire Context<br/>(from Pool)"]
    HP["Handle Request<br/>(Handlers & Middleware)"]
    EH["Error Handling<br/>(if needed)"]
    RC["Release Context<br/>(to Pool)"]

    AC --> HP
    HP --> EH
    EH --> RC
```

#### Explanation

- Reusing Context objects through this lifecycle keeps allocations to a minimum.
- Errors are propagated and handled consistently, and the context is reset after every request.

## Control Characters

Control-character handling depends on the value being processed. These policies
are intentionally different; a byte accepted in one context can be rejected or
encoded in another. C0 means U+0000 through U+001F, DEL is U+007F, and C1 means
U+0080 through U+009F.

| Value | Control-character policy | Tabs and non-ASCII text |
| --- | --- | --- |
| BasicAuth Authorization header | Reject bytes outside visible ASCII and HTAB before parsing credentials. | HTAB is allowed by this scan; the credential parser still enforces its whitespace rules. Non-ASCII header bytes are rejected. |
| BasicAuth decoded username and password | Reject Unicode C0, DEL and C1 controls before calling the authorizer. | HTAB is rejected. Valid non-control Unicode is accepted after UTF-8 validation and NFC normalization. |
| Request ID | Accept only a non-empty string of visible ASCII bytes; invalid IDs use the configured generator or the secure fallback. | HTAB and non-ASCII bytes are rejected. Spaces are allowed. |
| Proxy redirect Location | Reject ASCII C0 and DEL before resolving the URL. | HTAB is rejected. Non-ASCII bytes are left to URL parsing and validation. |
| User-controlled log fields | Replace ASCII C0 except HTAB, and DEL, with spaces through `internal/logtemplate`. | HTAB and non-ASCII bytes are preserved. |
| Content-Disposition filename | Delete Unicode C0, DEL and C1 controls, then trim surrounding whitespace. | HTAB is deleted. Non-control Unicode is preserved. |
| HTTP quoted-string contents | Escape quotes and backslashes with a backslash; encode CR and LF as `\r` and `\n`, and other C0 bytes and DEL as uppercase percent escapes. | HTAB is encoded as `%09` even though HTTP permits it. Non-ASCII bytes are preserved. This serializer does not validate its input. |
| SSE event ID and event name | Reject CR and LF, then trim surrounding ASCII spaces. | HTAB and other bytes are preserved by the field sanitizer. SSE data and comments have separate newline handling. |

`internal/bytepolicy` defines the byte sets of the BasicAuth, request ID and
quoted-string checks as word masks and byte predicates; each check keeps its own
eight-byte scan. BasicAuth hands the credentials to the Unicode control check at
the first word that holds a non-ASCII byte. Proxy redirect checks and log
scanning use `utils.IndexControl` and `utils.IndexControlExceptTab`.

These checks also apply to values supplied by application code. In particular,
fasthttp filters CR and LF on exported header writes, but does not reject every
other control byte. Fiber's validation, log scrubbing and serialization policies
are therefore still needed.
