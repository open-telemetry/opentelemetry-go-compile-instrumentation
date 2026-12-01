### Added

- Add compile-time instrumentation for opensearch-go v5 (#1439)
- Support otelc ignore directive (#1433)
- Add PR-gated release workflow and curated notes summary (#1518)
- Write instrumentation diff under --debug (#1333)
- Add compile-time instrumentation for gofiber/fiber/v2 (#1248) (#1250)
- Allow wrap_call replace to use only {{ .CallArgument N }} (#1612)
- Add labstack/echo/v4 route enrichment (#1367)
- Validate selected instrumentation metadata (#1630)
- Add CallReceiver and CallArguments to wrap_call templates (#1627)
- Run golangci-lint against instrumentation modules (#1613)
- Keep vendor mode for vendored projects (#1519)
- Match parameters and results by interface implementation (#1643)
- Wrap a whole composite literal with wrap_literal (#1647)
- Isolate netutil into its own module and prepare pkg for release (#1688)
- Use published pkg module in otelc and instrumentations (#1689)
- Add Kubernetes observability stack (#1678)
- Report why instrumentation rules were rejected in debug artifacts (#1719)
- Return selected configuration metadata (#1683)
- Couple runtime GLS instrumentation to otelc (#1747)
- Let inject_code raise language version of target package (#1609) (#1680)
- Generate otelc's locally declared attributes into pkg/otelcconv (#1631)
- Export ForceFlush to flush telemetry on demand (#1762)
- Add compile-time instrumentation for google.golang.org/genai (#1153)
- Add --timeout to bound the whole otelc build (#1805)
- Add spans for streamGenerateContent (#1829)
- Allow opt-in compilation outside the build lock (#1838)
- Let instrumentation register resource detectors (#1860)
- Discover instrumentations from manifest during pin (#1835)
- Add order to inject_code and expand_directive (#1863)
- Support go run (#1882)
- Match slice, map, chan and func types in type-name filters (#1937)

### Fixed

- Aggregate shutdown errors across providers (#1468)
- Bump golang.org/x/net to v0.60.0 (#1462)
- Client hook writes trace headers into the caller's request (#1461)
- Load each rule file only once (#1483)
- --profile-summary skips or fails on profile paths with glob characters (#1449)
- Record error types on spans and duration metrics (#1405)
- Preserve query text for Tx.StmtContext statements (#1470)
- End linodego and k8s spans when disabled mid-operation (#1228)
- End spans when disabled mid-operation (#1209)
- Resolve symbolic links before making a rule file's key absolute (#1515)
- Instrument builds that use a PGO profile (#1481)
- Rebuild the bundle tool when its sources change (#1463)
- Instrument ring shards created before the hook runs (#1098)
- Only strip ignore build constraints in add_file rules (#1358)
- Stop silently dropping telemetry on oversized bodies (#1459)
- Stop leaving Go's temporary work directory behind after every build (#1566)
- Mark injected code with line directives (#1499)
- Include server.address and server.port on duration metric (#1465) (#1466)
- Replace filepath.Glob with directory scanning (#1508)
- Unescape module cache versions in findModVersion (#1536)
- Prevent index out of range panic on empty toolexec arguments (#1539)
- Use RenderFile in line directive tests (#1577)
- Add_file emits an unparseable package clause in test builds (#1356)
- Stop overriding OTEL_BSP_MAX_EXPORT_BATCH_SIZE and OTEL_BSP_SCHEDULE_DELAY (#1420)
- Drop duplicate rules flag alias (#1578)
- Stop GetParam/GetReturnVal panicking for ordinary params on generic functions (#1284)
- Keep Easy Connect parameters out of the Oracle service name (#1517)
- Strip SQL Server instance name when a port is also given (#1516)
- Derive server.address from client's configured host (#873)
- Prevent duplicate spans with SDK native OpenTelemetry (#1572)
- Pass stats.End.EndTime to span.End() (#1592)
- Remove duplicate hook registration on Ring and Cluster clients (#1584)
- Stack traces lose their outermost frame (#1597)
- Tidy go.mod after the dependency update (#1633)
- Detect alias override shadowing at the injection point (#1504)
- Name the predicates and suggest all-of when where.file has several (#1616)
- Match a rule set only to the package it came from (#1605)
- Link builds that use -gcflags, such as debugger builds (#1555)
- Validate field entries in struct and literal rules (#1534)
- Link PGO builds whose profile has hot library code (#1567)
- Resolve symlinked ancestors in profile-path containment check (#1593)
- Turn SDK logs off by default and write them to stderr (#1569)
- Redact command argument values from db.query.text by default (#1201)
- Prevent leaking command arguments via Redis error messages (#1589)
- Cap unredacted argument length in db.query.text (#1590)
- Strip --toolexec double-dash flags from GOFLAGS (#1626)
- Discover add_file source imports during setup (#1588)
- A vet config without GoFiles fails the build (#1650)
- Collect imports from in-package test variants (#1635) (#1638)
- Apply each rule set only to the compile it was matched for (#1645)
- Skip duplicate inject_code rules (#1629)
- Retain hooks in Client.WithTimeout for go-redis v9.15.1 and later (#1637)
- Repair bundle regeneration and fork publishing (#1617)
- Strip the DSN protocol prefix from addresses (#1525)
- Forward the bundle publisher token to the worker (#1654)
- Identical builds generate a different otelc.runtime.go, breaking build caching (#1530)
- Hook linkname stubs redeclare or bind the wrong function (#1655)
- Expand directive rules on function literals (#1632)
- Fail early when //otelc:ignore is used without instrumentation/runtime (#1644)
- Avoid cache misses from unstable matched dependency order (#1506)
- Support FlushError in writerWrapper (#1085)
- Treat -buildvcs and -modcacherw as boolean flags (#1554)
- Correct Sentinel and Conn span endpoints (#1653)
- Allow several packages of one binary to declare the hook stack linknames (#1641)
- Apply tool file rules to packages with only _test.go files (#1642)
- Avoid import cycle for hook package dependencies (#1434)
- Build embedmd from the pinned v2 module (#1674)
- Skip the -p value when listing method_call source files (#1664)
- Look for hook functions only in the hook package's own files (#1667)
- Pass variadic arguments to ...any hooks (#1675)
- Instrument imports that a nested build resolves (#1687)
- Inject trace headers into copies of the caller's messages (#1670)
- Link builds that collect coverage with -cover (#1663)
- Link only the hooks each build target uses (#1699)
- Treat composite types as no-match in signature filters (#1693)
- Keep the build plan dry run's stdout out of the output (#1697)
- Do not count type conversions as calls in ignore sites (#1696)
- Select the rule sets of packages that otelc.runtime.go imports (#1700)
- Drop the fixed 30s package load timeout (#1703)
- Recover rule-added imports at link time on build cache hits (#1656)
- Package loads in toolexec fail for go build -C with a relative path (#1715)
- Wrap kafka write error with %w in grpcserverkafkaclient (#1724)
- Build with -json set in GOFLAGS (#1728)
- Instrument methods whose receiver has a blank type parameter (#1727)
- Honor signature filters on inject_code rules (#1677)
- Read method_call type info from go list -export on Go 1.28+ (#1741)
- Exit on the first SIGINT/SIGTERM when the app has no signal handler (#1730)
- Use the repository App for fork bundle repairs (#1660)
- Bound the PGO profile recording by time (#1748)
- Find before and after hooks declared in different files (#1739)
- Route fork bundle repairs to the environment token (#1745)
- Record cached prompt tokens (#1733)
- Preserve instrumentation of nested matching calls (#1752)
- Require otelc v1.2.0 in published rule files (#1381)
- Empty return-value HookContext methods instead of panicking when After is absent (#1479)
- Reject hooks whose parameters differ from the target by a pointer (#1755)
- Ignore known echo findings in govulncheck (#1756)
- Builds of one module with different work dirs race on go.mod (#1705)
- Record 200 when a handler flushes before setting a status (#1672)
- Invalidate warm builds when an injected-only package changes (#1662)
- Detect vendoring in the directory the build runs in (#1754)
- Reuse link-time import resolution across warm builds of one session (#1758)
- Match inject_code patterns inside switch and select cases (#1761)
- Resolve the module of named files that need build tags (#1760)
- Reject decl rule rewrites that cascade into a later const iota sibling (#1737)
- Handle missing What's Changed section in releasesummary (#1797)
- Stop emitting two spans per command with driver v1 (#1796)
- Record HTTP client and server metrics via httpconv builders (#1729)
- Give each add_file rule its own output file (#1792)
- Read -tags from a GOFLAGS token that is quoted as a whole (#1794)
- Print version bump notices to stderr (#1793)
- Reuse build cache across work dirs for internal GLS rules (#1771)
- Reject struct rule fields that collide with an existing field (#1716)
- Preserve transaction parent with SDK trace hooks (#1807)
- Import runtime under a free name for //otelc:ignore (#1813)
- Do not match function_call on a local that shadows the package (#1815)
- Drop files of an earlier bundle before extracting the current one (#1814)
- Skip rule-added imports whose batch load fails instead of failing the link (#1790)
- Match generic functions and types with explicit type arguments (#1816)
- Split failed link batch loads in halves (#1827)
- Restore the files of an interrupted build before the next one (#1822)
- Resolve build plan sources against the cd directory (#1825)
- Skip telemetry until pkg/runtime has initialized (#1717)
- Drop the stashed publish context when the call returns early (#1785)
- Keep connection attributes for a database opened during package initialization (#1784)
- Add bulk/mget batch size and keep Get 404 unset (#1722)
- Load the trace and SDK rules with the init module (#1765)
- Look for the generated runtime file in the -C directory (#1834)
- Back up the go.work.sum of the build directory's workspace (#1833)
- Prefix injected HookContext to prevent user package collision (#1831)
- Treat a .go build target as a file only when it exists (#1837)
- Lost otelc span when otelgrpc is also registered (#1766)
- Streaming spans report zero token usage when the response omits usage (#1841)
- Log the rules source with slog attributes (#1847)
- Keep a symbolic link in place when writing the file it points to (#1845)
- Keep the detected resource when one detector reports an error (#1846)
- Leave a shutdown signal alone when it is ignored at startup (#1821)
- Skip leading comments when naming the operation (#1787)
- Treat the go command's -debug flags as taking a value (#1853)
- Leave rule imports that do not load out of the injected package hash (#1840)
- Pass build flags through otelc setup (#1868)
- Allow go test with .go file targets (#1878)
- Accept a profile path under a directory whose name starts with two dots (#1879)
- Require func in raw code rules (#1880)
- Report rule import cycles from method_call rules before compiling (#1686)
- Reject rule files with more than one YAML document (#1887)
- Slow builds when glob function_call and literal rules match every file (#1892)
- Match root-targeted instrumentations with zero dependencies (#1891)
- Use platform auto-merge and drop the merge window (#1896)
- Read function literals in wrap_call Func* helpers (#1899)
- Escape dotted import paths in go:linkname targets (#1673)
- Report a function without a body instead of crashing (#1912)
- Print non-error panic values recovered from hooks (#1913)
- Include func rule hook packages in injected hash (#1914)
- Synchronize cleanup of shared app build directories (#1893)
- Rules for runtime drop otelc's runtime GLS and break //otelc:ignore (#1908)
- Surface go.mod restore failures after build (#1917)
- Slow builds when method_call rules match every package (#1916)
- Serialize release jobs and skip existing releases (#1942)
- Inject_code only reached the first init of a file (#1938)
- Keep non-empty interface types in hook stubs (#1915)
- Build with the go command's GOCACHE (#1857)
- Report a rule import that cannot be resolved instead of exiting (#1941)
- --timeout shows "otelc go test" as its value in --help (#1943)
- Otelc setup --help runs setup instead of printing help (#1944)

### Changed

- Add trace ids to a log line without al… (#1415)
- Pre-size request attribute slice (#1421)
- Cache GVK lookup per object type (#1288)
- Build query attributes with f… (#1416)
- Reuse buildFlags and share rule-file loading (#1472)
- Pre-size request attribute slice (#1422)
- Adopt upstream semconv symbols in the GenAI instrumentations (#1543)
- Pass hook state in structs (#1514)
- Make the matched-rule sort cheaper (#1658)
- Prepare instrumentation rules once per setup (#1553)
- Use otelcconv in openai-go v1, v2 and the shared streaming reader (#1800)
- Skip building the hook context when no hook uses it (#1718)
- Pre-size ParseFullMethod attribute slice (#1679)
- Use otelcconv (#1801)
- Drop in-repo instrumentation, bundle machinery, and upstream testing (#1842)
- Separate catalog generation from otelc (#1808)
- Import the rule's alias alongside the file's alias instead of rewriting generated code (#1884)

## What's Changed
* fix(pkg/runtime): aggregate shutdown errors across providers by @shubhamrai9122-creator in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1468
* docs(tool/data): document GetManifestJSON by @Garvity in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1475
* refactor(instrumentation/log): add trace ids to a log line without al… by @itssaharsh in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1415
* test(integration): cover nested added-import resolution cold by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1444
* feat(instrumentation): add compile-time instrumentation for opensearch-go v5 by @RichardoMrMu in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1439
* docs: add GenAI registry alignment ADR and compatibility matrix by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1371
* test(integration): consolidate client test builds to fix lock race by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1386
* fix(pkg/runtime): bump golang.org/x/net to v0.60.0 by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1462
* refactor(instrumentation/redis): pre-size request attribute slice by @atharvamhaske in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1421
* refactor(instrumentation/k8s.io/client-go): cache GVK lookup per object type by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1288
* fix(instrumentation/net/http): client hook writes trace headers into the caller's request by @ipsitapp8 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1461
* fix(deps): bump dependencies flagged by govulncheck by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1464
* chore(deps): bump github.com/quic-go/quic-go from 0.59.0 to 0.59.1 in /test/apps/gincustom/instrumentation by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1484
* fix(setup): load each rule file only once by @RomainMuller in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1483
* fix(deps): update module github.com/rabbitmq/amqp091-go to v1.14.0 [security] by @renovate[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1478
* chore: require GNU Make 3.82 or later by @RomainMuller in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1486
* feat: support otelc ignore directive by @hannahkm in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1433
* fix(cmd/otelc): --profile-summary skips or fails on profile paths with glob characters by @ipsitapp8 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1449
* chore(ci): force HTTP/1.1 for Go module downloads in test workflows by @NameHaibinZhang in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1489
* chore(deps): bump github.com/rabbitmq/amqp091-go from 1.13.0 to 1.14.0 in /test/apps/amqpclient by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1476
* fix(instrumentation/linodego): record error types on spans and duration metrics by @darkraider01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1405
* fix(instrumentation/database/sql): preserve query text for Tx.StmtContext statements by @shivv23 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1470
* fix(instrumentation): end linodego and k8s spans when disabled mid-operation by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1228
* fix(instrumentation/database/sql): end spans when disabled mid-operation by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1209
* chore(ci): add .tools/yamlfmt to Check YAML Formatting path filters by @vaibhavmahiwal in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1509
* fix(tool/internal/setup): resolve symbolic links before making a rule file's key absolute by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1515
* fix(tool): instrument builds that use a PGO profile by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1481
* chore: add Copilot code review instructions by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1441
* refactor(instrumentation/database/sql): build query attributes with f… by @itssaharsh in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1416
* fix(build): rebuild the bundle tool when its sources change by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1463
* fix(redis): instrument ring shards created before the hook runs by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1098
* fix(tool/internal/instrument): only strip ignore build constraints in add_file rules by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1358
* refactor(tool/internal/setup): reuse buildFlags and share rule-file loading by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1472
* chore(ci): pin Go build toolchain to go1.26.10 by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1532
* chore(deps): bump github.com/klauspost/compress to v1.18.7 by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1537
* feat(ci): add PR-gated release workflow and curated notes summary by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1518
* chore(ci): auto-resolve otelc-bundle.tgz merge conflicts on pull requests by @NameHaibinZhang in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1485
* chore(ci): skip otelbot jobs when App credentials are not configured by @NameHaibinZhang in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1547
* fix(instrumentation/openai): stop silently dropping telemetry on oversized bodies by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1459
* test(instrumentation/gin): use t.Setenv instead of os.Setenv by @kehach07 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1568
* feat(tool): write instrumentation diff under --debug by @darkraider01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1333
* fix(tool): stop leaving Go's temporary work directory behind after every build by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1566
* fix(instrument): mark injected code with line directives by @RomainMuller in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1499
* fix(instrumentation/anthropic): include server.address and server.port on duration metric (#1465) by @Labreo in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1466
* test(instrumentation/openai): run the v3 client end to end by @RichardoMrMu in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1432
* fix(tool/internal/instrument): replace filepath.Glob with directory scanning by @shivv23 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1508
* fix(tool/internal/setup): unescape module cache versions in findModVersion by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1536
* fix(tool/cmd): prevent index out of range panic on empty toolexec arguments by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1539
* chore(ci): trigger markdown lint workflow on config changes by @vaibhavmahiwal in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1545
* fix(instrument): use RenderFile in line directive tests by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1577
* fix(tool/internal/instrument): add_file emits an unparseable package clause in test builds by @krsatyamthakur-droid in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1356
* chore(config): run go mod tidy after Renovate updates by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1585
* chore(deps): bump Testcontainers to v0.44.0 by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1575
* refactor(tool/internal/setup): skip the full dependency load in standalone otelc pin by @DeathGun44 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1541
* chore(deps): bump benchmark gRPC to v1.83.2 by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1573
* chore(test): add e2e test for gin cross-process tracing by @SatyamPandey-07 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/669
* fix(pkg/runtime): stop overriding OTEL_BSP_MAX_EXPORT_BATCH_SIZE and OTEL_BSP_SCHEDULE_DELAY by @geekant in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1420
* chore(deps): bump test MongoDB driver to v1.17.10 by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1574
* fix(tool/cmd): drop duplicate rules flag alias by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1578
* fix(tool/internal/instrument): stop GetParam/GetReturnVal panicking for ordinary params on generic functions by @darkraider01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1284
* fix(database/sql): keep Easy Connect parameters out of the Oracle service name by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1517
* docs(adr): add ADR 0006 for semconv telemetry contract organization by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1542
* fix(database/sql): strip SQL Server instance name when a port is also given by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1516
* fix(instrumentation/linodego): derive server.address from client's configured host by @bhuvan-somisetty in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/873
* fix(instrumentation/anthropic): prevent duplicate spans with SDK native OpenTelemetry by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1572
* fix(instrumentation/grpc): pass stats.End.EndTime to span.End() by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1592
* fix(instrumentation/redis): remove duplicate hook registration on Ring and Cluster clients by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1584
* feat(instrumentation): add compile-time instrumentation for gofiber/fiber/v2 (#1248) by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1250
* refactor(instrumentation/kafka-go): pre-size request attribute slice by @atharvamhaske in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1422
* fix(deps): update all dependencies by @renovate[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1493
* chore(deps): bump github.com/gofiber/fiber/v2 from 2.52.13 to 2.52.14 in /test/apps/fiberserver by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1619
* chore(deps): bump github.com/klauspost/compress from 1.18.5 to 1.18.7 in /test/apps/fiberserver by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1620
* fix(tool/ex): stack traces lose their outermost frame by @krsatyamthakur-droid in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1597
* fix(gofiber): tidy go.mod after the dependency update by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1633
* fix(tool/internal/instrument): detect alias override shadowing at the injection point by @shivv23 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1504
* fix(tool/internal/setup): name the predicates and suggest all-of when where.file has several by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1616
* fix(tool/internal/instrument): match a rule set only to the package it came from by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1605
* fix(tool): link builds that use -gcflags, such as debugger builds by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1555
* fix(tool/rule): validate field entries in struct and literal rules by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1534
* test(instrumentation/openai): pin the streaming span lifecycle by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1382
* fix(tool): link PGO builds whose profile has hot library code by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1567
* fix(tool/cmd/otelc): resolve symlinked ancestors in profile-path containment check by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1593
* feat(tool/internal/rule): allow wrap_call replace to use only {{ .CallArgument N }} by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1612
* fix(pkg/runtime): turn SDK logs off by default and write them to stderr by @atharvamhaske in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1569
* fix(instrumentation/redis): redact command argument values from db.query.text by default by @bhuvan-somisetty in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1201
* feat(instrumentation/echo): add labstack/echo/v4 route enrichment by @atharvamhaske in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1367
* chore: tidy go.mod and go.sum after #1367 by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1648
* fix(instrumentation/redis): prevent leaking command arguments via Redis error messages by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1589
* fix(instrumentation/redis): cap unredacted argument length in db.query.text by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1590
* fix(tool/util): strip --toolexec double-dash flags from GOFLAGS by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1626
* fix(tool): discover add_file source imports during setup by @darkraider01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1588
* fix(tool): a vet config without GoFiles fails the build by @krsatyamthakur-droid in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1650
* fix(deps): update module github.com/gofiber/fiber/v2 to v2.52.14 [security] by @renovate[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1621
* fix(deps): update module github.com/labstack/echo/v4 to v4.16.1 [security] by @renovate[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1649
* fix(tool/internal/pkgload): collect imports from in-package test variants (#1635) by @Labreo in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1638
* fix(tool): apply each rule set only to the compile it was matched for by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1645
* chore(deps): bump github.com/labstack/echo/v4 from 4.15.4 to 4.16.3 in /test/apps/echoserver by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1651
* fix(tool/internal/instrument): skip duplicate inject_code rules by @vshalpnjabi in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1629
* fix(instrumentation/redis): retain hooks in Client.WithTimeout for go-redis v9.15.1 and later by @darkraider01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1637
* fix(ci): repair bundle regeneration and fork publishing by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1617
* chore: regenerate otelc-bundle.tgz by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1652
* fix(database/sql): strip the DSN protocol prefix from addresses by @paoValle in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1525
* feat(configuration): validate selected instrumentation metadata by @ADITYA-CODE-SOURCE in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1630
* fix(ci): forward the bundle publisher token to the worker by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1654
* fix(tool): identical builds generate a different otelc.runtime.go, breaking build caching by @krsatyamthakur-droid in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1530
* test(tool/internal/pkgload): visit test variants with packages.Visit and strengthen test-only import tests by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1639
* refactor(instrumentation): adopt upstream semconv symbols in the GenAI instrumentations by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1543
* feat(tool/internal/instrument): add CallReceiver and CallArguments to wrap_call templates by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1627
* fix(tool/internal/instrument): hook linkname stubs redeclare or bind the wrong function by @vshalpnjabi in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1655
* fix(tool/internal/instrument): expand directive rules on function literals by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1632
* fix(tool/internal/setup): fail early when //otelc:ignore is used without instrumentation/runtime by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1644
* refactor(instrumentation/database/sql): pass hook state in structs by @itssaharsh in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1514
* docs: fix stale paths, links and make targets in READMEs and guides by @ipsitapp8 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1501
* fix(tool): avoid cache misses from unstable matched dependency order by @dpchan in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1506
* fix(instrumentation/net/http/server): support FlushError in writerWrapper by @gyanranjanpanda in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1085
* docs(semconv): document the id: to ref: fix when an attribute graduates upstream by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1564
* test(integration): wait for the server span before signalling in gRPC… by @itssaharsh in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1425
* fix(tool/internal/setup): treat -buildvcs and -modcacherw as boolean flags by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1554
* test(instrumentation/database/sql): cover pre-sized request attribute slice by @Labreo in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1549
* feat(lint): run golangci-lint against instrumentation modules by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1613
* fix(redis): correct Sentinel and Conn span endpoints by @darkraider01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1653
* test(instrumentation/redis): use any instead of interface{} in the go-redis tests by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1661
* feat(setup): keep vendor mode for vendored projects by @RomainMuller in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1519
* fix(tool): allow several packages of one binary to declare the hook stack linknames by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1641
* test(grpc): add regression tests for non-recording / non-sampled spans by @KHARSHAVARDHAN-eng in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1106
* fix(tool/internal/setup): apply tool file rules to packages with only _test.go files by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1642
* feat(tool): match parameters and results by interface implementation by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1643
* fix(tool): avoid import cycle for hook package dependencies by @vizansh in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1434
* feat(tool/rule): wrap a whole composite literal with wrap_literal by @atharvamhaske in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1647
* fix(build): build embedmd from the pinned v2 module by @paoValle in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1674
* fix(tool/internal/instrument): skip the -p value when listing method_call source files by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1664
* fix(tool/internal/instrument): look for hook functions only in the hook package's own files by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1667
* test(integration): accept PUT or POST method in opensearch client test by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1676
* chore: Update Renovate configuration for ci dependencies by @thompson-tomo in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1682
* fix(tool/internal/instrument): pass variadic arguments to ...any hooks by @vaibhavmahiwal in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1675
* test(setup): fix hook package loading in TestGenerateRuntimePerPackageWritesTestOnlyPackage by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1691
* fix(tool): instrument imports that a nested build resolves by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1687
* feat(pkg): isolate netutil into its own module and prepare pkg for release by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1688
* chore(setup): revert "feat(setup): keep vendor mode for vendored projects (#1519)" by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1690
* fix(instrumentation/kafka-go): inject trace headers into copies of the caller's messages by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1670
* fix(tool): link builds that collect coverage with -cover by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1663
* feat(pkg): use published pkg module in otelc and instrumentations by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1689
* fix(tool/internal/setup): link only the hooks each build target uses by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1699
* fix(tool/internal/ast): treat composite types as no-match in signature filters by @vshalpnjabi in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1693
* fix(tool/internal/setup): keep the build plan dry run's stdout out of the output by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1697
* fix(tool/internal/instrument): do not count type conversions as calls in ignore sites by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1696
* refactor(tool/internal/setup): make the matched-rule sort cheaper by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1658
* fix(tool/internal/setup): select the rule sets of packages that otelc.runtime.go imports by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1700
* fix(deps): bump klauspost/compress and brotli to fix govulncheck findings by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1701
* fix(tool/internal/setup): drop the fixed 30s package load timeout by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1703
* fix(tool): recover rule-added imports at link time on build cache hits by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1656
* refactor(tool/internal/setup): prepare instrumentation rules once per setup by @darkraider01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1553
* chore: Modify Renovate configuration for Go modules by @thompson-tomo in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1681
* fix(tool): package loads in toolexec fail for go build -C with a relative path by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1715
* docs: document that a hook can run before its package is initialized by @shubhamrai9122-creator in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1732
* test: replace Fatalf and Errorf with Fatal and Error when format verbs are not used by @kehach07 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1723
* fix(test/apps): wrap kafka write error with %w in grpcserverkafkaclient by @kehach07 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1724
* test(hook): replace t.Errorf with t.Error in MockHookContext tests by @kehach07 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1725
* fix(tool): build with -json set in GOFLAGS by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1728
* feat(demo): add Kubernetes observability stack by @shivv23 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1678
* fix(tool/internal/instrument): instrument methods whose receiver has a blank type parameter by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1727
* chore(ci): enable race detector for unit tests on ubuntu-latest amd64 by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1692
* chore: Add grouping for major Docker dependency updates by @thompson-tomo in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1736
* chore: Update Renovate configuration for CI dependencies by @thompson-tomo in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1738
* fix(tool/rule): honor signature filters on inject_code rules by @vshalpnjabi in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1677
* fix(tool/internal/instrument): read method_call type info from go list -export on Go 1.28+ by @Itz-Agasta in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1741
* fix(runtime): exit on the first SIGINT/SIGTERM when the app has no signal handler by @maheshrijal in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1730
* fix(ci): use the repository App for fork bundle repairs by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1660
* fix(test/integration): bound the PGO profile recording by time by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1748
* fix(tool/internal/instrument): find before and after hooks declared in different files by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1739
* fix(ci): route fork bundle repairs to the environment token by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1745
* fix(instrumentation/openai): record cached prompt tokens by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1733
* feat(tool): report why instrumentation rules were rejected in debug artifacts by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1719
* feat(setup): return selected configuration metadata by @ADITYA-CODE-SOURCE in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1683
* fix(tool): preserve instrumentation of nested matching calls by @poojarishreyas in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1752
* fix(instrumentation): require otelc v1.2.0 in published rule files by @hmmftg in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1381
* feat(tool): couple runtime GLS instrumentation to otelc by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1747
* fix(tool/internal/instrument): empty return-value HookContext methods instead of panicking when After is absent by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1479
* chore(format): make format swaps the openai semconv import for the published stripe semconv by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1702
* fix(tool/internal/instrument): reject hooks whose parameters differ from the target by a pointer by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1755
* fix(ci): ignore known echo findings in govulncheck by @atharvamhaske in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1756
* fix(tool/internal/setup): builds of one module with different work dirs race on go.mod by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1705
* fix(instrumentation/net/http): record 200 when a handler flushes before setting a status by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1672
* fix(tool): invalidate warm builds when an injected-only package changes by @atharvamhaske in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1662
* feat(tool/rule): let inject_code raise language version of target package (#1609) by @Labreo in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1680
* feat(schemas): generate otelc's locally declared attributes into pkg/otelcconv by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1631
* fix(tool/internal/setup): detect vendoring in the directory the build runs in by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1754
* chore(deps): update module go.opentelemetry.io/otel/trace to v1.47.0 [security] by @renovate[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1779
* chore(deps): bump go.opentelemetry.io/otel/trace from 1.46.0 to 1.47.0 in /test/apps/logslogrus by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1780
* chore(deps): bump go.opentelemetry.io/otel/trace from 1.46.0 to 1.47.0 in /test/apps/logslog by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1789
* test(integration): re-record the PGO profile until it makes Note hot by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1769
* fix(tool): reuse link-time import resolution across warm builds of one session by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1758
* fix(tool/internal/instrument): match inject_code patterns inside switch and select cases by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1761
* docs: note that target: main misses the main package under go test by @Itz-Agasta in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1763
* fix(tool/internal/pkgload): resolve the module of named files that need build tags by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1760
* fix(tool/internal/instrument): reject decl rule rewrites that cascade into a later const iota sibling by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1737
* chore(deps): bump go.opentelemetry.io/otel/trace from 1.44.0 to 1.47.0 in /test by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1778
* chore(deps): bump go.opentelemetry.io/otel/sdk from 1.46.0 to 1.47.0 in /test/apps/logslogrus by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1777
* chore(test): add e2e test for MongoDB client instrumentation by @sanjana2505006 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1199
* chore(tool/data): regenerate otelc-bundle.tgz by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1791
* fix(ci): handle missing What's Changed section in releasesummary by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1797
* fix(instrumentation/mongo): stop emitting two spans per command with driver v1 by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1796
* chore(config): migrate Renovate config by @renovate[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1799
* test(demo): replace context.Background with t.Context in gRPC demo tests by @kehach07 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1726
* feat(runtime): export ForceFlush to flush telemetry on demand by @ETS2K7 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1762
* fix(instrumentation/net/http): record HTTP client and server metrics via httpconv builders by @alexrios in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1729
* fix(tool/internal/instrument): give each add_file rule its own output file by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1792
* fix(tool/util): read -tags from a GOFLAGS token that is quoted as a whole by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1794
* fix(tool/internal/setup): print version bump notices to stderr by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1793
* fix(tool): reuse build cache across work dirs for internal GLS rules by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1771
* fix(tool/rule): reject struct rule fields that collide with an existing field by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1716
* fix(instrumentation/database/sql): preserve transaction parent with SDK trace hooks by @hmmftg in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1807
* refactor(instrumentation/openai): use otelcconv in openai-go v1, v2 and the shared streaming reader by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1800
* chore(deps): bump go.opentelemetry.io/otel/sdk from 1.46.0 to 1.47.0 in /test/apps/dbclienttx by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1810
* chore(deps): bump go.opentelemetry.io/otel/trace from 1.46.0 to 1.47.0 in /test/apps/logszap by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1811
* fix(tool): import runtime under a free name for //otelc:ignore by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1813
* fix(tool/internal/instrument): do not match function_call on a local that shadows the package by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1815
* fix(tool/internal/setup): drop files of an earlier bundle before extracting the current one by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1814
* refactor(tool/internal/instrument): skip building the hook context when no hook uses it by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1718
* feat(instrumentation/genai): add compile-time instrumentation for google.golang.org/genai by @prabindersinghh in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1153
* fix(tool/internal/instrument): skip rule-added imports whose batch load fails instead of failing the link by @jay23606 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1790
* refactor(instrumentation/grpc): pre-size ParseFullMethod attribute slice by @sakshichitnis27 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1679
* refactor(instrumentation/anthropic): use otelcconv by @vedant21-oss in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1801
* fix(tool/internal/instrument): match generic functions and types with explicit type arguments by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1816
* fix(instrument): split failed link batch loads in halves by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1827
* chore(deps): bump google.golang.org/grpc from 1.66.2 to 1.83.2 in /test/apps/geminiclient by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1824
* fix(tool/internal/setup): restore the files of an interrupted build before the next one by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1822
* fix(tool/internal/setup): resolve build plan sources against the cd directory by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1825
* feat(tool): add --timeout to bound the whole otelc build by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1805
* test(integration): stop the compiler folding extra.Note in the PGO test by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1830
* chore(deps): bump go.opentelemetry.io/otel/trace from 1.44.0 to 1.47.0 in /test/apps/geminiclient by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1832
* feat(instrumentation/genai): add spans for streamGenerateContent by @prabindersinghh in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1829
* fix(instrumentation): skip telemetry until pkg/runtime has initialized by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1717
* fix(instrumentation/amqp): drop the stashed publish context when the call returns early by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1785
* fix(instrumentation/database/sql): keep connection attributes for a database opened during package initialization by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1784
* fix(instrumentation/olivere/elastic): add bulk/mget batch size and keep Get 404 unset by @akshatagarwl in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1722
* fix(instrumentation/otel): load the trace and SDK rules with the init module by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1765
* fix(tool/internal/setup): look for the generated runtime file in the -C directory by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1834
* chore(deps): bump go.opentelemetry.io/otel/trace from 1.46.0 to 1.47.0 in /test/apps/amqpclient by @dependabot[bot] in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1836
* fix(tool/internal/setup): back up the go.work.sum of the build directory's workspace by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1833
* fix(tool/internal/instrument): prefix injected HookContext to prevent user package collision by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1831
* fix(tool/internal/setup): treat a .go build target as a file only when it exists by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1837
* fix(instrumentation/grpc): lost otelc span when otelgrpc is also registered by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1766
* fix(instrumentation/openai): streaming spans report zero token usage when the response omits usage by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1841
* fix(tool/internal/setup): log the rules source with slog attributes by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1847
* fix(tool/util): keep a symbolic link in place when writing the file it points to by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1845
* fix(pkg/runtime): keep the detected resource when one detector reports an error by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1846
* fix(pkg/runtime): leave a shutdown signal alone when it is ignored at startup by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1821
* chore: regenerate otelc-bundle.tgz by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1849
* chore(ci): improve release workflows and support release branches by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1859
* fix(instrumentation/database/sql): skip leading comments when naming the operation by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1787
* fix(tool/internal/setup): treat the go command's -debug flags as taking a value by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1853
* feat(setup): allow opt-in compilation outside the build lock by @akshatagarwl in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1838
* fix(tool/internal/setup): leave rule imports that do not load out of the injected package hash by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1840
* feat(pkg/runtime): let instrumentation register resource detectors by @wpessers in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1860
* fix(tool/cmd/otelc): pass build flags through otelc setup by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1868
* feat(tool/internal/setup): discover instrumentations from manifest during pin by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1835
* feat(tool): add order to inject_code and expand_directive by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1863
* fix(tool/internal/setup): allow go test with .go file targets by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1878
* fix(tool/cmd/otelc): accept a profile path under a directory whose name starts with two dots by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1879
* fix(tool/rule): require func in raw code rules by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1880
* feat(tool/internal/setup): support go run by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1882
* refactor: drop in-repo instrumentation, bundle machinery, and upstream testing by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1842
* fix(tool): report rule import cycles from method_call rules before compiling by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1686
* refactor(config): separate catalog generation from otelc by @ADITYA-CODE-SOURCE in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1808
* docs: update documentation and references post contrib split by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1885
* fix(tool/internal/rule): reject rule files with more than one YAML document by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1887
* test(testutil): remove the unused RequireNoDanglingParents helper by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1889
* refactor(tool): import the rule's alias alongside the file's alias instead of rewriting generated code by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1884
* fix(tool): slow builds when glob function_call and literal rules match every file by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1892
* fix(tool/internal/setup): match root-targeted instrumentations with zero dependencies by @om7057 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1891
* chore(renovate): enable auto-merge for non-major updates and remove moved rules by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1890
* fix(renovate): use platform auto-merge and drop the merge window by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1896
* fix(tool/internal/instrument): read function literals in wrap_call Func* helpers by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1899
* fix(tool): escape dotted import paths in go:linkname targets by @RichardoMrMu in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1673
* fix(tool/internal/instrument): report a function without a body instead of crashing by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1912
* fix(tool/internal/instrument): print non-error panic values recovered from hooks by @poojarishreyas in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1913
* fix(tool/internal/setup): include func rule hook packages in injected hash by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1914
* fix(testutil): synchronize cleanup of shared app build directories by @YuvrajLamba01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1893
* chore(ci): release automation follow-ups from PR #1859 review by @darccio in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1924
* chore(ci): allow perf conventional commit type in PR labeler by @kakkoyun in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1925
* fix(tool): rules for runtime drop otelc's runtime GLS and break //otelc:ignore by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1908
* fix(tool/internal/setup): surface go.mod restore failures after build by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1917
* feat(tool/internal/ast): match slice, map, chan and func types in type-name filters by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1937
* fix(tool): slow builds when method_call rules match every package by @rarguelloF in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1916
* fix(ci): serialize release jobs and skip existing releases by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1942
* chore(ci): attest release binaries and harden release workflows by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1945
* fix(tool/internal/instrument): inject_code only reached the first init of a file by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1938
* fix(tool/internal/instrument): keep non-empty interface types in hook stubs by @Aryanbhargava18 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1915
* fix(tool/internal/setup): build with the go command's GOCACHE by @Elvand-Lie in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1857
* docs: clarify build-lock scope, contention, and nested invocation behavior by @YuvrajLamba01 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1894
* fix(tool/internal/imports): report a rule import that cannot be resolved instead of exiting by @vignesh2027 in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1941
* fix(tool/cmd/otelc): --timeout shows "otelc go test" as its value in --help by @omlahore in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1943
* fix(tool/cmd/otelc): otelc setup --help runs setup instead of printing help by @omlahore in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1944
* chore(tool/data): update instrumentation manifest to v0.1.0 by @amazingakai in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1948

## New Contributors
* @shubhamrai9122-creator made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1468
* @Garvity made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1475
* @RichardoMrMu made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1439
* @vaibhavmahiwal made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1509
* @Elvand-Lie made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1566
* @DeathGun44 made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1541
* @geekant made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1420
* @vshalpnjabi made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1629
* @paoValle made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1525
* @dpchan made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1506
* @KHARSHAVARDHAN-eng made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1106
* @thompson-tomo made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1682
* @Itz-Agasta made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1741
* @maheshrijal made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1730
* @poojarishreyas made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1752
* @hmmftg made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1381
* @ETS2K7 made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1762
* @alexrios made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1729
* @prabindersinghh made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1153
* @jay23606 made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1790
* @sakshichitnis27 made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1679
* @akshatagarwl made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1722
* @wpessers made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1860
* @YuvrajLamba01 made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1893
* @omlahore made their first contribution in https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/pull/1943

**Full Changelog**: https://github.com/open-telemetry/opentelemetry-go-compile-instrumentation/compare/v1.2.0...v1.3.0
