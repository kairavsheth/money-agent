package com.expenseengine.sms.model;

import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/** Normalized output from one matched SMS rule. Values remain strings by design. */
public final class ParsedExpenseMessage {
    public final String sender;
    public final String senderKey;
    public final String institution;
    public final String patternUid;
    public final String sortUid;
    public final String smsType;
    public final String accountType;
    /**
     * The matched pattern's own {@code account_type}, before any transaction-type override. An override such as
     * {@code bill_pay} describes the transaction (e.g. a card bill paid from a bank account), so the account itself
     * is still of this type.
     */
    public final String ruleAccountType;
    public final String transactionType;
    public final String category;
    public final String categorySource;
    public final Map<String, String> fields;
    public final Map<String, Boolean> flags;
    /** The rule's date format strings in order (SimpleDateFormat syntax); empty when none. */
    public final List<String> dateFormats;
    /** Per-format use_sms_time flag, parallel to {@link #dateFormats}. */
    public final List<Boolean> dateFormatUseSmsTime;
    /** True when the date field, or any of its formats, has use_sms_time. */
    public final boolean dateUseSmsTime;
    /** Regex groups 0..n of the match (null entries for non-participating groups). */
    public final List<String> groups;
    /** SMS receive time in epoch millis, or null when the host passed none. */
    public final Long smsTimeMillis;
    /** The rule's chaining rule when chaining is enabled for it, else null. */
    public final ChainingRule chainingRule;

    public ParsedExpenseMessage(
            String sender,
            String senderKey,
            String institution,
            String patternUid,
            String sortUid,
            String smsType,
            String accountType,
            String transactionType,
            String category,
            String categorySource,
            Map<String, String> fields,
            Map<String, Boolean> flags,
            List<String> dateFormats,
            List<Boolean> dateFormatUseSmsTime,
            boolean dateUseSmsTime,
            List<String> groups,
            Long smsTimeMillis,
            ChainingRule chainingRule) {
        this(sender, senderKey, institution, patternUid, sortUid, smsType, accountType, accountType, transactionType,
                category, categorySource, fields, flags, dateFormats, dateFormatUseSmsTime, dateUseSmsTime, groups,
                smsTimeMillis, chainingRule);
    }

    public ParsedExpenseMessage(
            String sender,
            String senderKey,
            String institution,
            String patternUid,
            String sortUid,
            String smsType,
            String accountType,
            String ruleAccountType,
            String transactionType,
            String category,
            String categorySource,
            Map<String, String> fields,
            Map<String, Boolean> flags,
            List<String> dateFormats,
            List<Boolean> dateFormatUseSmsTime,
            boolean dateUseSmsTime,
            List<String> groups,
            Long smsTimeMillis,
            ChainingRule chainingRule) {
        this.sender = sender;
        this.senderKey = senderKey;
        this.institution = institution;
        this.patternUid = patternUid;
        this.sortUid = sortUid;
        this.smsType = smsType;
        this.accountType = accountType;
        this.ruleAccountType = ruleAccountType;
        this.transactionType = transactionType;
        this.category = category;
        this.categorySource = categorySource;
        this.fields = Collections.unmodifiableMap(new LinkedHashMap<>(fields));
        this.flags = Collections.unmodifiableMap(new LinkedHashMap<>(flags));
        this.dateFormats = Collections.unmodifiableList(new ArrayList<>(dateFormats));
        this.dateFormatUseSmsTime = Collections.unmodifiableList(new ArrayList<>(dateFormatUseSmsTime));
        this.dateUseSmsTime = dateUseSmsTime;
        this.groups = Collections.unmodifiableList(new ArrayList<>(groups));
        this.smsTimeMillis = smsTimeMillis;
        this.chainingRule = chainingRule;
    }
}
