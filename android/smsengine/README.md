<!-- Copied from kairavsheth/txnTracker smsengine/ at 26ff139 (Kairav asked on 2026-12-07 for SMS parsing to use this engine). Update it from there, not here; protocol/direction_table.json is that repo's protocol copy. -->

# :smsengine

Plain `java-library` (Java 17, no Android plugin, no `android.*` / `org.json`) wrapping the extracted
SMS expense-rule engine. Package `com.expenseengine.sms`. Builds and tests on any JDK, no Android SDK.

The first commit on this branch ("Copy extracted SMS engine verbatim") is the untouched source
(`rules.json` is byte-identical, sha256 `a209facc...d898`); every deviation below is a diff on top of it.

## Usage

```java
ExpenseSmsEngine engine = new ExpenseSmsEngine(ruleStore, BuildConfig.VERSION_CODE); // RuleStore: host impl
engine.installBundledRules();                 // classpath /rules.json  (or installBundledRules(InputStream))
SmsParseResult r = engine.parse(sender, body, new Date(receivedAt));
```

Host-side helpers (`...sms.host`): `DirectionTable.of(msg, body)`, `Amounts.toPaise(str)`,
`SmsDates.parse(...)`. Multi-message chaining: `...sms.chain.ChainingExecutor`.

## Deviations from the verbatim copy

1. **No Android.** `SmsRuleRepository` takes a `RuleStore` (read/write active rules JSON,
   get/set installed version) instead of `Context`/`SharedPreferences`/`openFileOutput`; `InMemoryRuleStore`
   is provided, the Android implementation belongs in another module. `org.json` replaced by Gson
   `JsonParser` (version and `min_app_version` may be JSON numbers or numeric strings, as in the bundled
   file, and a missing/invalid one throws `IllegalArgumentException`, like `getInt`). Gate semantics unchanged:
   rejected when `min_app_version > appVersionCode` or `version <= installed`.
   `installBundledRules(InputStream)` replaces the asset-name variant; `installBundledRulesFromClasspath()`
   loads `/rules.json`. `ExpenseSmsEngine(RuleStore, int)`; added `ruleIndexes()` for diagnostics.
   A store with nothing installed still yields `RULES_NOT_LOADED` from `parse`.
2. **Date formats exposed.** `ParsedExpenseMessage` gained `dateFormats` (rule's format strings in order),
   `dateFormatUseSmsTime` (parallel per-format flags), `dateUseSmsTime` (field- or format-level).
   `fields.date` behaves as before. The old `fields["date_formats"]` count entry is **removed**.
   rules.json has 188 distinct format strings (incl. sentinels such as `''`, `today`, `'immediately'`).
3. **Regexes compiled once** at index build: `SmsPatternRule.compiledRegex`,
   `compiledPosTypePatterns` (parallel to `pos_type_rules.rules`), `RuleIndexes.blacklistPattern`, and
   sender regexes. A rule whose regex does not compile is skipped (never indexed) and counted in
   `RuleIndexes.uncompilableRuleCount` (plus `...PosTypePatternCount`, `...SenderRegexCount`,
   `blacklistRegexInvalid`); previously that would throw. A bad pos-type option never matches; a bad
   sender regex is ignored. Bundled rules: 0 failures. Order (sort_UID), `find()` and the reparse loop are unchanged.
4. **Typed chaining rule.** `data_fields.chaining_rule` is now `model.ChainingRule` (not `JsonObject`).
   `ParsedExpenseMessage` also carries `groups` (regex groups 0..n), `smsTimeMillis` and `chainingRule`
   (only when `enable_chaining` is true). The 12-argument constructor is replaced by a longer one.
5. **New code:** `chain/*`, `host/*`, `RuleStore`, `InMemoryRuleStore`, tests.

## Chaining executor

Survey of the 82 chaining rules: `parent_selection` criteria use parent fields `amount, pan, note, pnr,
name, event_location, date, sms_time, deleted, pattern_UID`; match types `exact`, `contains`, `none` and
also **`delta`** (time window in ms in `match_value`; 64 on `date`, 6 on `sms_time`, 0 ms to 2 days), which
the brief did not list. Child side is `{field}` (the child's parsed field of that name), `{group_id}` (12) or `{value}` literal
(`name` = Ola, Indian Railway, ...). `parent_match` has `parent_override` ([{deleted?, incomplete?}]) and
`child_override` ([{parent_field, child_field}] copies, or {deleted?, incomplete?}); `parent_nomatch` (6
rules) only `child_override: [{deleted: true}]`.

Backing in the recovered original (`recovered_original/xf/c.java`): `h()` (l.637-696) turns a
`parent_selection` entry into a criterion; it maps `exact/contains/none` to filter codes ONLY/INCLUDE/EXCLUDE
only for parent fields `deleted` and `pattern_UID` (l.664-684); for `group_id` child fields it reads the
regex group, normalizing `amount` via `Double.parseDouble` and `pnr` via `o()` (l.649-662); `delta`
carries `match_value` (l.639-642). `i()`/`j()`/`g()` (l.624-735) build the match/nomatch override lists;
`parent_override` becomes deleted/incomplete flags, `child_override` a parent_field->child_field copy or
deleted/incomplete flags. `ShortSms.shouldDeleteChild()` (components/ShortSms.java:501) confirms
nomatch -> child deleted. **The code that evaluates criteria against stored rows is not in the recovered
sources**, so `ChainingExecutor` is an inference: every criterion must hold; exact = equality (amount by
paise, pnr edge-trimmed, others trimmed case-insensitive), contains = parent value contains child value,
delta = |parent time - child time| <= match_value; `deleted`/`pattern_UID`: none = exclude, exact = only,
contains = no constraint (pattern_UID compares to the child's own pattern); overrides as above (copy
direction is parent field -> child field); several matches -> most recent `sms_time`, else `date`, ties
first in list; empty `parent_selection` matches nothing. The original has no recovered tie rule.

`ChainingExecutor.apply(child, childDateMillis, candidates)` -> `ChainOutcome` (`matchedParent`,
`parentFieldUpdates` (always empty with current rules), `childFieldUpdates`, `parentDeleted/Incomplete`,
`childDeleted/Incomplete`). **The host chooses the candidate window**, e.g. stored rows from the same
sender institution within the last ~7 days (amount/pan criteria have no window of their own; delta
criteria then narrow it) and supplies `ChainCandidate.get(field)` / `getTimeMillis("date"|"sms_time")`.
Child fields `pnr`, `name`, `event_*`, `contact` are not extracted by this engine (it only emits
pan/amount/pos/balances/note/location/currency/date/reference), so event-type rules cannot match on
those fields; transaction rules (amount/pan/date) work.

## Host helpers

- `DirectionTable`: follows `protocol/direction_table.json` (bundled copy `src/main/resources/direction_table.json`,
  a test asserts it is byte-identical to the protocol file). `of(type, incomeFlag, body)` and
  `of(ParsedExpenseMessage, body)` return a `DirectionResult` (`Direction` CR/DR/NOT_TRANSACTION +
  `DirectionSource` TABLE/KEYWORD/FALLBACK). Listed types map through the table (`credit` cr, `balance`
  notTransaction, everything else listed dr, source TABLE); `income==true` overrides to cr (TABLE) unless the
  table says notTransaction; `income` false/absent changes nothing. A null or unlisted type uses keyword
  inference on the body (case-insensitive whole words): only cr words -> cr/KEYWORD, only dr -> dr/KEYWORD,
  neither or both -> dr/FALLBACK. smsType `statement` -> NOT_TRANSACTION/TABLE in the `ParsedExpenseMessage`
  overload is a phone-side pre-filter **outside the contract** (the JSON does not mention it).
- `Amounts.toPaise`: string arithmetic only; null for garbage, negatives, >2 decimals, absurd lengths.
- `SmsDates.parse`: order is epoch-millis (use_sms_time) -> formats in order -> SMS time. A format with
  `use_sms_time` or with no date fields (`'immediate'`, `today`, `''`) means "use SMS time" and stops
  (mirrors the original loop, c.java ~l.286-310); 2-digit years are 2000+; yearless formats take the latest
  year on/before the SMS date (original used the SMS year); not lenient (31-02 fails). Time of day is
  consumed but only a `LocalDate` is returned. `Result.fellBack` is true whenever SMS time was used.
  The 5-argument overload cannot see per-format flags; use the 6-argument one with
  `ParsedExpenseMessage.dateFormatUseSmsTime` for exact original behaviour.

## Building

Root `./gradlew :smsengine:test` needs the project's Gradle daemon JVM (JDK 25 per
`gradle/gradle-daemon-jvm.properties`) and the Android SDK for `:app`. Without them, run the module
standalone with a scratch settings file that includes only `:smsengine` and the same version catalog.

## Round 2 note

The engine is unchanged in round 2. What changed is what the app does with its output: the parse pipeline now runs the
`TxnHooks` (account tracking, location, rules, duplicate detection) after each stored transaction, and per-merchant
rules replace the old auto-fill. See `core/README.md`.
