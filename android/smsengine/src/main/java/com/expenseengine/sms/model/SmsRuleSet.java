package com.expenseengine.sms.model;

import com.google.gson.annotations.SerializedName;
import java.util.ArrayList;
import java.util.List;
import java.util.regex.Pattern;

/** Gson model for the original rules.json asset. */
public final class SmsRuleSet {
    @SerializedName("blacklist_regex") public String blacklistRegex;
    @SerializedName("min_app_version") public String minimumAppVersion;
    public String version;
    public List<SenderDefinition> rules = new ArrayList<>();

    public static final class SenderDefinition {
        @SerializedName("full_name") public String displayName;
        public String name;
        @SerializedName("sender_UID") public String senderUid;
        public List<String> senders = new ArrayList<>();
        @SerializedName("sender_regexes") public List<String> senderRegexes;
        @SerializedName("set_account_as_expense") public Boolean expenseAccount;
        @SerializedName("sms_preprocessor") public SmsPreprocessor preprocessor;
        public List<SmsPatternRule> patterns = new ArrayList<>();
    }

    public static final class SmsPreprocessor {
        @SerializedName("replace") public String searchRegex;
        @SerializedName("by") public String replacement;
    }

    public static final class SmsPatternRule {
        @SerializedName("account_type") public String accountType;
        @SerializedName("account_name_override") public String accountNameOverride;
        @SerializedName("pattern_UID") public String patternUid;
        @SerializedName("sort_UID") public String sortUid;
        @SerializedName("sms_type") public String smsType;
        @SerializedName("set_account_as_expense") public Boolean expenseAccount;
        public Boolean obsolete;
        public Boolean reparse;
        public String regex;
        @SerializedName("data_fields") public DataFields dataFields = new DataFields();

        // Populated while the repository builds its indexes; not JSON fields.
        public transient SenderDefinition sender;
        public transient long numericSenderUid;
        /** Compiled {@link #regex}; set at index build, never null for an indexed rule. */
        public transient Pattern compiledRegex;
        /** Compiled pos_type_rules option patterns, parallel to {@code posTypeRule.rules}; null entry = not compilable. */
        public transient List<Pattern> compiledPosTypePatterns;
    }

    public static final class DataFields {
        @SerializedName("transaction_type") public String transactionType;
        @SerializedName("transaction_type_rule") public TransactionTypeRule transactionTypeRule;
        @SerializedName("transaction_category") public String transactionCategory;
        @SerializedName("pos_type_rules") public PosTypeRule posTypeRule;
        public FieldValue pan;
        public FieldValue pos;
        public FieldValue amount;
        @SerializedName("account_balance") public FieldValue accountBalance;
        @SerializedName("outstanding_balance") public FieldValue outstandingBalance;
        public DateField date;
        public FieldValue note;
        public FieldValue location;
        public FieldValue currency;
        @SerializedName("network_reference_id") public NetworkReferenceField networkReferenceId;
        @SerializedName("set_txn_as_expense") public Boolean setTransactionAsExpense;
        public Boolean deleted;
        public Boolean incomplete;
        @SerializedName("enable_chaining") public Boolean enableChaining;
        @SerializedName("show_notification") public Boolean showNotification;
        @SerializedName("chaining_rule") public ChainingRule chainingRule;
    }

    /** A value supplied by a capture group, multiple groups, or a literal. */
    public static class FieldValue {
        @SerializedName("group_id") public Integer groupId;
        @SerializedName("group_ids") public List<Integer> groupIds;
        public String value;
        @SerializedName("set_no_pos") public Boolean setNoPos;
        public String prefix;
        @SerializedName("txn_direction") public String transactionDirection;
    }

    public static final class DateField extends FieldValue {
        @SerializedName("use_sms_time") public Boolean useSmsTime;
        public List<DateFormat> formats;
    }

    public static final class DateFormat {
        public String format;
        @SerializedName("use_sms_time") public Boolean useSmsTime;
    }

    public static final class TransactionTypeRule {
        @SerializedName("group_id") public Integer groupId;
        public List<TransactionTypeOption> rules = new ArrayList<>();
    }

    public static final class TransactionTypeOption {
        @SerializedName("txn_type") public String transactionType;
        public String value = "";
        @SerializedName("acc_type_override") public String accountTypeOverride;
        @SerializedName("pos_override") public String posOverride;
        @SerializedName("set_no_pos") public Boolean setNoPos;
    }

    public static final class PosTypeRule {
        @SerializedName("group_id") public Integer groupId;
        public List<PosTypeOption> rules = new ArrayList<>();
    }

    public static final class PosTypeOption {
        public String value;
        public String category;
        @SerializedName("income_flag_override") public Boolean incomeFlagOverride;
    }

    public static final class NetworkReferenceField {
        @SerializedName("group_id") public Integer groupId;
        @SerializedName("is_upi") public boolean upi;
        @SerializedName("is_imps") public boolean imps;
        @SerializedName("is_neft") public boolean neft;
        @SerializedName("is_rtgs") public boolean rtgs;
    }
}
