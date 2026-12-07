package com.expenseengine.sms;

import com.expenseengine.sms.model.SmsRuleSet;
import com.google.gson.Gson;
import com.google.gson.JsonElement;
import com.google.gson.JsonObject;
import com.google.gson.JsonParseException;
import com.google.gson.JsonParser;
import java.io.ByteArrayOutputStream;
import java.io.FileNotFoundException;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Comparator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.regex.Pattern;
import java.util.regex.PatternSyntaxException;

/**
 * Named extraction of the original `xf.b` rule loader/indexer.
 *
 * It owns the active rule document (through a {@link RuleStore}) and prepares the two parser
 * indexes: exact sender ID -> sorted rules, and sender regex -> sorted rules. All regexes are
 * compiled once here, not per message.
 */
public final class SmsRuleRepository {
    /** Classpath location of the rule document bundled with this module. */
    public static final String BUNDLED_RULES_RESOURCE = "/rules.json";

    private final RuleStore store;
    private final Gson gson;
    private final int appVersionCode;
    private RuleIndexes indexes;

    public SmsRuleRepository(RuleStore store, Gson gson, int appVersionCode) {
        this.store = store;
        this.gson = gson;
        this.appVersionCode = appVersionCode;
    }

    /** Installs a bundled rule document (e.g. from an asset stream) when newer than the active copy. */
    public boolean installBundledRules(InputStream input) throws IOException {
        try (InputStream in = input) {
            return installOrUpdateRules(readUtf8(in));
        }
    }

    /** Installs the {@code /rules.json} classpath resource bundled with this module. */
    public boolean installBundledRulesFromClasspath() throws IOException {
        InputStream input = SmsRuleRepository.class.getResourceAsStream(BUNDLED_RULES_RESOURCE);
        if (input == null) {
            throw new FileNotFoundException("Classpath resource " + BUNDLED_RULES_RESOURCE + " not found");
        }
        return installBundledRules(input);
    }

    /**
     * Accepts a GCM/API-delivered JSON document. Mirrors the original version
     * and minimum-app-version gate, but lets the host provide its own version.
     */
    public synchronized boolean installOrUpdateRules(String json) throws IOException {
        int candidateVersion;
        int minimumAppVersion;
        try {
            JsonElement root = JsonParser.parseString(json);
            if (!root.isJsonObject()) {
                throw new IllegalArgumentException("Rules JSON must be an object");
            }
            JsonObject document = root.getAsJsonObject();
            candidateVersion = requiredInt(document, "version");
            minimumAppVersion = requiredInt(document, "min_app_version");
        } catch (JsonParseException | IllegalStateException | NumberFormatException error) {
            throw new IllegalArgumentException("Rules JSON must include integer version and min_app_version", error);
        }
        int installedVersion = store.getInstalledVersion();
        if (minimumAppVersion > appVersionCode || candidateVersion <= installedVersion) {
            return false;
        }
        store.writeActiveRules(json);
        store.setInstalledVersion(candidateVersion);
        indexes = null;
        return true;
    }

    /** Like org.json's getInt: accepts a JSON number or a numeric string; throws if absent. */
    private static int requiredInt(JsonObject document, String name) {
        JsonElement value = document.get(name);
        if (value == null || !value.isJsonPrimitive()) {
            throw new IllegalArgumentException("Rules JSON must include integer version and min_app_version");
        }
        return value.getAsInt();
    }

    /** Loads the active rule copy and creates parser indexes. */
    public synchronized RuleIndexes loadAndIndexRules() throws IOException {
        if (indexes != null) {
            return indexes;
        }
        String json = store.readActiveRules();
        if (json == null) {
            throw new FileNotFoundException("No active rules installed");
        }
        SmsRuleSet ruleSet = gson.fromJson(json, SmsRuleSet.class);
        if (ruleSet == null || ruleSet.rules == null) {
            throw new IllegalArgumentException("Rules JSON did not deserialize to a rule set");
        }
        indexes = buildIndexes(ruleSet);
        return indexes;
    }

    /** Allows a host to use custom/persisted JSON without writing the active file. */
    public synchronized RuleIndexes indexRulesJson(String json) {
        SmsRuleSet ruleSet = gson.fromJson(json, SmsRuleSet.class);
        if (ruleSet == null || ruleSet.rules == null) {
            throw new IllegalArgumentException("Rules JSON did not deserialize to a rule set");
        }
        indexes = buildIndexes(ruleSet);
        return indexes;
    }

    private static Pattern compileOrNull(String regex) {
        if (regex == null) {
            return null;
        }
        try {
            return Pattern.compile(regex);
        } catch (PatternSyntaxException error) {
            return null;
        }
    }

    private static RuleIndexes buildIndexes(SmsRuleSet ruleSet) {
        Map<String, List<SmsRuleSet.SmsPatternRule>> literalSenders = new LinkedHashMap<>();
        Map<Pattern, List<SmsRuleSet.SmsPatternRule>> regexSenders = new LinkedHashMap<>();
        int uncompilableRules = 0;
        int uncompilablePosTypePatterns = 0;
        int uncompilableSenderRegexes = 0;
        List<SmsRuleSet.SenderDefinition> groups = new ArrayList<>(ruleSet.rules);
        Collections.sort(groups, Comparator.comparingLong(SmsRuleRepository::senderUidAsLong));

        for (SmsRuleSet.SenderDefinition group : groups) {
            List<SmsRuleSet.SmsPatternRule> preparedRules = new ArrayList<>(group.patterns.size());
            for (SmsRuleSet.SmsPatternRule rule : group.patterns) {
                rule.sender = group;
                rule.numericSenderUid = senderUidAsLong(group);
                if (rule.expenseAccount == null) {
                    rule.expenseAccount = group.expenseAccount == null ? Boolean.TRUE : group.expenseAccount;
                }
                rule.compiledRegex = compileOrNull(rule.regex);
                if (rule.compiledRegex == null) {
                    uncompilableRules++; // Skipped: never indexed, so never matched.
                    continue;
                }
                rule.compiledPosTypePatterns = null;
                if (rule.dataFields != null && rule.dataFields.posTypeRule != null
                        && rule.dataFields.posTypeRule.rules != null) {
                    List<Pattern> compiled = new ArrayList<>(rule.dataFields.posTypeRule.rules.size());
                    for (SmsRuleSet.PosTypeOption option : rule.dataFields.posTypeRule.rules) {
                        Pattern pattern = compileOrNull(option.value);
                        if (option.value != null && pattern == null) {
                            uncompilablePosTypePatterns++;
                        }
                        compiled.add(pattern);
                    }
                    rule.compiledPosTypePatterns = compiled;
                }
                preparedRules.add(rule);
            }
            preparedRules.sort(Comparator.comparingLong(SmsRuleRepository::sortUidAsLong));
            for (String sender : group.senders) {
                String key = sender.toUpperCase(Locale.ROOT);
                literalSenders.computeIfAbsent(key, ignored -> new ArrayList<>()).addAll(preparedRules);
                literalSenders.get(key).sort(Comparator.comparingLong(SmsRuleRepository::sortUidAsLong));
            }
            if (group.senderRegexes != null) {
                for (String senderRegex : group.senderRegexes) {
                    Pattern senderPattern = compileOrNull(senderRegex);
                    if (senderPattern == null) {
                        uncompilableSenderRegexes++;
                        continue;
                    }
                    regexSenders.computeIfAbsent(senderPattern, ignored -> new ArrayList<>()).addAll(preparedRules);
                }
            }
        }
        Pattern blacklist = compileOrNull(ruleSet.blacklistRegex);
        boolean blacklistInvalid = ruleSet.blacklistRegex != null && blacklist == null;
        return new RuleIndexes(ruleSet.blacklistRegex, blacklist, literalSenders, regexSenders,
                uncompilableRules, uncompilablePosTypePatterns, uncompilableSenderRegexes, blacklistInvalid);
    }

    private static long senderUidAsLong(SmsRuleSet.SenderDefinition sender) {
        try {
            return Long.parseLong(sender.senderUid);
        } catch (NumberFormatException ignored) {
            return 0L;
        }
    }

    private static long sortUidAsLong(SmsRuleSet.SmsPatternRule rule) {
        try {
            return Long.parseLong(rule.sortUid);
        } catch (NumberFormatException ignored) {
            return 0L;
        }
    }

    private static String readUtf8(InputStream input) throws IOException {
        ByteArrayOutputStream output = new ByteArrayOutputStream();
        byte[] buffer = new byte[8192];
        int bytesRead;
        while ((bytesRead = input.read(buffer)) != -1) {
            output.write(buffer, 0, bytesRead);
        }
        return output.toString(StandardCharsets.UTF_8.name());
    }

    public static final class RuleIndexes {
        public final String blacklistRegex;
        /** Compiled {@link #blacklistRegex}; null when absent or when it failed to compile. */
        public final Pattern blacklistPattern;
        public final Map<String, List<SmsRuleSet.SmsPatternRule>> literalSenders;
        public final Map<Pattern, List<SmsRuleSet.SmsPatternRule>> regexSenders;
        /** Pattern rules skipped because their {@code regex} failed to compile. */
        public final int uncompilableRuleCount;
        /** pos_type_rules option regexes that failed to compile (those options never match). */
        public final int uncompilablePosTypePatternCount;
        /** sender_regexes entries that failed to compile (skipped). */
        public final int uncompilableSenderRegexCount;
        public final boolean blacklistRegexInvalid;

        private RuleIndexes(
                String blacklistRegex,
                Pattern blacklistPattern,
                Map<String, List<SmsRuleSet.SmsPatternRule>> literalSenders,
                Map<Pattern, List<SmsRuleSet.SmsPatternRule>> regexSenders,
                int uncompilableRuleCount,
                int uncompilablePosTypePatternCount,
                int uncompilableSenderRegexCount,
                boolean blacklistRegexInvalid) {
            this.blacklistRegex = blacklistRegex;
            this.blacklistPattern = blacklistPattern;
            this.literalSenders = literalSenders;
            this.regexSenders = regexSenders;
            this.uncompilableRuleCount = uncompilableRuleCount;
            this.uncompilablePosTypePatternCount = uncompilablePosTypePatternCount;
            this.uncompilableSenderRegexCount = uncompilableSenderRegexCount;
            this.blacklistRegexInvalid = blacklistRegexInvalid;
        }
    }
}
