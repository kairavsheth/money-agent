package com.expenseengine.sms;

import com.expenseengine.sms.model.ChainingRule;
import com.expenseengine.sms.model.ParsedExpenseMessage;
import com.expenseengine.sms.model.SmsParseResult;
import com.expenseengine.sms.model.SmsRuleSet;
import java.util.ArrayList;
import java.util.Date;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/** Named extraction of the sender normalization and match loop in original `xf.c`. */
public final class SmsRuleParser {
    private static final Pattern ALPHANUMERIC_SENDER = Pattern.compile("(?i)[A-Z]{2}-?[!,A-Z,0-9]{1,8}\\s*");
    private static final Pattern NUMERIC_SENDER = Pattern.compile("(?i)[0-9]{1,9}\\s*");
    private static final Pattern THREE_PART_SENDER = Pattern.compile("(?i)[A-Z]{2}-?[!,A-Z,0-9]{1,8}-[A-Z]");

    private final SmsRuleRepository ruleRepository;

    public SmsRuleParser(SmsRuleRepository ruleRepository) {
        this.ruleRepository = ruleRepository;
    }

    public SmsParseResult parse(String rawSender, String messageBody, Date smsTimestamp) {
        final SmsRuleRepository.RuleIndexes indexes;
        try {
            indexes = ruleRepository.loadAndIndexRules();
        } catch (Exception ignored) {
            return new SmsParseResult(SmsParseResult.Status.RULES_NOT_LOADED, null, new ArrayList<>());
        }

        String senderKey = normalizeSender(rawSender, indexes);
        if (senderKey == null) {
            return new SmsParseResult(SmsParseResult.Status.INVALID_SENDER, null, new ArrayList<>());
        }
        List<SmsRuleSet.SmsPatternRule> candidateRules = findCandidateRules(senderKey, indexes);
        if (candidateRules == null || candidateRules.isEmpty()) {
            return fallback(senderKey, messageBody, indexes);
        }

        String remainingBody = messageBody.replaceAll("\\s{2,}", " ");
        List<ParsedExpenseMessage> parsed = new ArrayList<>();
        while (!remainingBody.isEmpty()) {
            SmsRuleSet.SmsPatternRule selectedRule = null;
            Matcher selectedMatch = null;
            for (SmsRuleSet.SmsPatternRule rule : candidateRules) {
                Matcher matcher = rule.compiledRegex.matcher(remainingBody);
                if (matcher.find()) {
                    selectedRule = rule;
                    selectedMatch = matcher;
                    break; // Original xf.c.d: first sort_UID-ordered match wins.
                }
            }
            if (selectedRule == null) {
                break;
            }
            ParsedExpenseMessage parsedMessage = extractMatch(
                    rawSender, senderKey, selectedRule, selectedMatch, smsTimestamp);
            if (parsedMessage != null) {
                parsed.add(parsedMessage);
            }
            if (!Boolean.TRUE.equals(selectedRule.reparse)) {
                break;
            }
            remainingBody = selectedMatch.replaceFirst("");
        }
        if (parsed.isEmpty()) {
            return fallback(senderKey, messageBody, indexes);
        }
        return new SmsParseResult(SmsParseResult.Status.PARSED, senderKey, parsed);
    }

    /** Mirrors `xf.c.k`: strip Android routing prefixes only when they map to a known sender. */
    public String normalizeSender(String sender, SmsRuleRepository.RuleIndexes indexes) {
        String upper = sender.toUpperCase(Locale.ROOT);
        if (!ALPHANUMERIC_SENDER.matcher(upper).matches()
                && !NUMERIC_SENDER.matcher(upper).matches()
                && !THREE_PART_SENDER.matcher(upper).matches()) {
            return null;
        }
        String[] parts = upper.split("-");
        if (parts.length == 3) {
            return parts[1];
        }
        if (parts.length == 2) {
            return THREE_PART_SENDER.matcher(upper).matches() ? parts[0] : parts[1];
        }
        if (NUMERIC_SENDER.matcher(upper).matches()) {
            return parts[0];
        }
        String withoutRoute = upper.substring(2).trim();
        if (indexes.literalSenders.containsKey(withoutRoute)) {
            return upper.substring(2);
        }
        if (indexes.literalSenders.containsKey(upper.trim())) {
            return upper;
        }
        if (matchesSenderRegex(withoutRoute, indexes)) {
            return upper.substring(2);
        }
        if (matchesSenderRegex(upper.trim(), indexes)) {
            return upper;
        }
        return upper.length() >= 7 ? upper.substring(2) : upper;
    }

    private static boolean matchesSenderRegex(String sender, SmsRuleRepository.RuleIndexes indexes) {
        for (Pattern regex : indexes.regexSenders.keySet()) {
            if (regex.matcher(sender).find()) {
                return true;
            }
        }
        return false;
    }

    /** True when a normalized sender key has at least one rule. */
    public boolean hasRulesFor(String senderKey, SmsRuleRepository.RuleIndexes indexes) {
        List<SmsRuleSet.SmsPatternRule> rules = findCandidateRules(senderKey, indexes);
        return rules != null && !rules.isEmpty();
    }

    private static List<SmsRuleSet.SmsPatternRule> findCandidateRules(
            String senderKey, SmsRuleRepository.RuleIndexes indexes) {
        List<SmsRuleSet.SmsPatternRule> literalRules = indexes.literalSenders.get(senderKey.trim());
        if (literalRules != null) {
            return literalRules;
        }
        for (Map.Entry<Pattern, List<SmsRuleSet.SmsPatternRule>> entry : indexes.regexSenders.entrySet()) {
            if (entry.getKey().matcher(senderKey.trim()).find()) {
                return entry.getValue();
            }
        }
        return null;
    }

    private static SmsParseResult fallback(
            String senderKey, String body, SmsRuleRepository.RuleIndexes indexes) {
        boolean blacklisted = indexes.blacklistPattern != null
                && indexes.blacklistPattern.matcher(body.replace("\n", "").toLowerCase(Locale.ROOT)).find();
        return new SmsParseResult(
                blacklisted ? SmsParseResult.Status.BLACKLISTED_OR_OTP : SmsParseResult.Status.UNMATCHED,
                senderKey,
                new ArrayList<>());
    }

    private static ParsedExpenseMessage extractMatch(
            String rawSender,
            String senderKey,
            SmsRuleSet.SmsPatternRule rule,
            Matcher matcher,
            Date smsTimestamp) {
        SmsRuleSet.DataFields data = rule.dataFields;
        Map<String, String> fields = new LinkedHashMap<>();
        Map<String, Boolean> flags = new LinkedHashMap<>();
        String pos = extractValue(data.pos, matcher);
        String transactionType = data.transactionType;
        String accountType = rule.accountType;

        if (data.transactionTypeRule != null && data.transactionTypeRule.groupId != null) {
            String discriminator = group(matcher, data.transactionTypeRule.groupId);
            String lowerCaseDiscriminator = discriminator == null ? "" : discriminator.trim().toLowerCase(Locale.ROOT);
            for (SmsRuleSet.TransactionTypeOption option : data.transactionTypeRule.rules) {
                String ruleValue = option.value == null ? "" : option.value;
                if (lowerCaseDiscriminator.contains(ruleValue)) {
                    transactionType = option.transactionType;
                    if (option.accountTypeOverride != null && !option.accountTypeOverride.isEmpty()) {
                        accountType = option.accountTypeOverride;
                    }
                    if (option.posOverride != null && !option.posOverride.isEmpty()) {
                        pos = option.posOverride;
                        flags.put("no_pos", true);
                    }
                    if (Boolean.TRUE.equals(option.setNoPos)) {
                        flags.put("no_pos", true);
                    }
                    fields.put("transaction_type_discriminator", lowerCaseDiscriminator);
                    break;
                }
            }
        }
        if ("ignore".equalsIgnoreCase(accountType)) {
            return null; // Same drop behavior as the original account-type mapping.
        }

        put(fields, "pan", extractValue(data.pan, matcher));
        put(fields, "amount", extractValue(data.amount, matcher));
        put(fields, "pos", trimEdgePunctuation(pos));
        put(fields, "account_balance", extractValue(data.accountBalance, matcher));
        put(fields, "outstanding_balance", extractValue(data.outstandingBalance, matcher));
        put(fields, "note", prefixedValue(data.note, matcher));
        put(fields, "location", extractValue(data.location, matcher));
        put(fields, "currency", extractValue(data.currency, matcher));
        List<String> dateFormats = new ArrayList<>();
        List<Boolean> dateFormatUseSmsTime = new ArrayList<>();
        boolean dateUseSmsTime = putDate(fields, data.date, matcher, smsTimestamp, dateFormats, dateFormatUseSmsTime);
        if (data.networkReferenceId != null) {
            put(fields, "network_reference_id", group(matcher, data.networkReferenceId.groupId));
            fields.put("network_reference_type", networkReferenceType(data.networkReferenceId));
        }

        String category = data.transactionCategory;
        String categorySource = category == null ? null : "transaction_category";
        if (data.posTypeRule != null && data.posTypeRule.groupId != null) {
            String discriminator = group(matcher, data.posTypeRule.groupId);
            String lowerCaseDiscriminator = discriminator == null ? "" : discriminator.trim().toLowerCase(Locale.ROOT);
            List<SmsRuleSet.PosTypeOption> options = data.posTypeRule.rules;
            for (int i = 0; i < options.size(); i++) {
                SmsRuleSet.PosTypeOption option = options.get(i);
                Pattern optionPattern = rule.compiledPosTypePatterns == null ? null : rule.compiledPosTypePatterns.get(i);
                if (optionPattern != null && optionPattern.matcher(lowerCaseDiscriminator).find()) {
                    category = option.category;
                    categorySource = "pos_type_rules";
                    if (option.incomeFlagOverride != null) {
                        flags.put("income", option.incomeFlagOverride);
                    }
                    break;
                }
            }
        }

        copyFlag(flags, "deleted", data.deleted);
        copyFlag(flags, "incomplete", data.incomplete);
        copyFlag(flags, "expense", data.setTransactionAsExpense);
        copyFlag(flags, "expense_account", rule.expenseAccount);
        copyFlag(flags, "chaining_enabled", data.enableChaining);
        copyFlag(flags, "show_notification", data.showNotification);
        if (Boolean.TRUE.equals(data.pos == null ? null : data.pos.setNoPos)) {
            flags.put("no_pos", true);
        }

        String institution = rule.sender.displayName != null ? rule.sender.displayName : rule.sender.name;
        List<String> groups = new ArrayList<>(matcher.groupCount() + 1);
        for (int i = 0; i <= matcher.groupCount(); i++) {
            groups.add(matcher.group(i));
        }
        ChainingRule chainingRule = Boolean.TRUE.equals(data.enableChaining) ? data.chainingRule : null;
        return new ParsedExpenseMessage(
                rawSender, senderKey, institution, rule.patternUid, rule.sortUid, rule.smsType,
                accountType, rule.accountType, transactionType, category, categorySource, fields, flags,
                dateFormats, dateFormatUseSmsTime, dateUseSmsTime, groups,
                smsTimestamp == null ? null : smsTimestamp.getTime(), chainingRule);
    }

    private static void put(Map<String, String> fields, String name, String value) {
        if (value != null) {
            fields.put(name, value);
        }
    }

    private static void copyFlag(Map<String, Boolean> flags, String name, Boolean value) {
        if (value != null) {
            flags.put(name, value);
        }
    }

    private static String extractValue(SmsRuleSet.FieldValue field, Matcher matcher) {
        if (field == null) {
            return null;
        }
        if (field.groupId != null && field.groupId >= 0) {
            return group(matcher, field.groupId);
        }
        if (field.groupIds != null && !field.groupIds.isEmpty()) {
            StringBuilder value = new StringBuilder();
            for (Integer groupId : field.groupIds) {
                String group = group(matcher, groupId);
                if (group == null) {
                    continue;
                }
                if (value.length() > 0) {
                    value.append(" - ");
                }
                value.append(group);
            }
            return value.toString();
        }
        return field.value;
    }

    private static String prefixedValue(SmsRuleSet.FieldValue field, Matcher matcher) {
        String value = extractValue(field, matcher);
        if (value == null || field == null || field.prefix == null || field.prefix.isEmpty()) {
            return value;
        }
        return field.prefix + " " + value;
    }

    private static String group(Matcher matcher, Integer groupId) {
        if (groupId == null || groupId < 0 || groupId > matcher.groupCount()) {
            return null;
        }
        return matcher.group(groupId);
    }

    /**
     * Writes {@code fields.date} (raw capture, else SMS epoch millis string for field-level
     * use_sms_time) and fills the format lists. Returns whether the date field or any of its
     * formats has use_sms_time.
     */
    private static boolean putDate(
            Map<String, String> fields, SmsRuleSet.DateField field, Matcher matcher, Date smsTimestamp,
            List<String> formatStrings, List<Boolean> formatUseSmsTime) {
        if (field == null) {
            return false;
        }
        String capturedDate = extractValue(field, matcher);
        if (capturedDate != null) {
            fields.put("date", capturedDate);
        } else if (Boolean.TRUE.equals(field.useSmsTime) && smsTimestamp != null) {
            fields.put("date", Long.toString(smsTimestamp.getTime()));
        }
        boolean useSmsTime = Boolean.TRUE.equals(field.useSmsTime);
        if (field.formats != null) {
            for (SmsRuleSet.DateFormat format : field.formats) {
                formatStrings.add(format.format == null ? "" : format.format);
                boolean formatFlag = Boolean.TRUE.equals(format.useSmsTime);
                formatUseSmsTime.add(formatFlag);
                useSmsTime |= formatFlag;
            }
        }
        return useSmsTime;
    }

    private static String networkReferenceType(SmsRuleSet.NetworkReferenceField reference) {
        if (reference.upi) return "upi";
        if (reference.imps) return "imps";
        if (reference.neft) return "neft";
        if (reference.rtgs) return "rtgs";
        return "unknown";
    }

    private static String trimEdgePunctuation(String value) {
        if (value == null) {
            return null;
        }
        return value.replaceAll("(?i)[^a-z0-9\\)\\]]*$", "")
                .replaceAll("(?i)^[^a-z0-9\\)\\]]*", "");
    }
}
