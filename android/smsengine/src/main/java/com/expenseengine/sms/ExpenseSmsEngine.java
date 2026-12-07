package com.expenseengine.sms;

import com.expenseengine.sms.model.SmsParseResult;
import com.google.gson.Gson;
import java.io.IOException;
import java.io.InputStream;
import java.util.Date;

/** Public entry point for the extracted expense SMS engine (pure JVM). */
public final class ExpenseSmsEngine {
    private final SmsRuleRepository ruleRepository;
    private final SmsRuleParser ruleParser;

    public ExpenseSmsEngine(RuleStore ruleStore, int appVersionCode) {
        this.ruleRepository = new SmsRuleRepository(ruleStore, new Gson(), appVersionCode);
        this.ruleParser = new SmsRuleParser(ruleRepository);
    }

    /** Installs the {@code rules.json} bundled on this module's classpath. */
    public boolean installBundledRules() throws IOException {
        return ruleRepository.installBundledRulesFromClasspath();
    }

    /** Installs a rule document read from a host-provided stream (e.g. an Android asset). */
    public boolean installBundledRules(InputStream input) throws IOException {
        return ruleRepository.installBundledRules(input);
    }

    /** Call only after authenticating a remote rule-document source. */
    public boolean installRemoteRules(String rulesJson) throws IOException {
        return ruleRepository.installOrUpdateRules(rulesJson);
    }

    /** The compiled indexes (loads them if needed); mainly for diagnostics and tests. */
    public SmsRuleRepository.RuleIndexes ruleIndexes() throws IOException {
        return ruleRepository.loadAndIndexRules();
    }

    /**
     * True when {@code sender} normalizes to a sender id that has rules (literal or sender-regex).
     * False for personal numbers, malformed ids, unknown senders, and when no rules are loaded.
     */
    public boolean isKnownSender(String sender) {
        if (sender == null) {
            return false;
        }
        SmsRuleRepository.RuleIndexes indexes;
        try {
            indexes = ruleRepository.loadAndIndexRules();
        } catch (Exception ignored) {
            return false;
        }
        String key = ruleParser.normalizeSender(sender, indexes);
        return key != null && ruleParser.hasRulesFor(key, indexes);
    }

    public SmsParseResult parse(String sender, String messageBody, Date smsTimestamp) {
        return ruleParser.parse(sender, messageBody, smsTimestamp);
    }
}
