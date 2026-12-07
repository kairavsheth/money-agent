package com.expenseengine.sms.model;

import com.google.gson.annotations.SerializedName;
import java.util.ArrayList;
import java.util.List;

/**
 * Typed form of {@code data_fields.chaining_rule} (previously a raw JsonObject).
 * Shapes and names follow the recovered {@code RulesChainingRule}.
 */
public final class ChainingRule {
    @SerializedName("parent_selection") public List<ParentSelection> parentSelection = new ArrayList<>();
    @SerializedName("parent_match") public ParentMatch parentMatch;
    @SerializedName("parent_nomatch") public ParentNoMatch parentNoMatch;

    public static final class ParentSelection {
        @SerializedName("parent_field") public String parentField;
        /** exact | contains | none | delta (delta is time-window; see ChainingExecutor). */
        @SerializedName("match_type") public String matchType;
        /** Window in milliseconds for {@code delta}. */
        @SerializedName("match_value") public Long matchValue;
        @SerializedName("child_field") public ChildField childField;
    }

    /** Where the child's side of a comparison comes from: a field name, a regex group, or a literal. */
    public static final class ChildField {
        public String field;
        @SerializedName("group_id") public Integer groupId;
        public String value;
    }

    public static final class ParentMatch {
        @SerializedName("parent_override") public List<ParentOverride> parentOverride = new ArrayList<>();
        @SerializedName("child_override") public List<ChildOverride> childOverride = new ArrayList<>();
    }

    public static final class ParentNoMatch {
        @SerializedName("child_override") public List<ChildOverride> childOverride = new ArrayList<>();
    }

    public static final class ParentOverride {
        public Boolean deleted;
        public Boolean incomplete;
    }

    /** Either copies {@code parent_field} into {@code child_field}, or sets deleted/incomplete on the child. */
    public static final class ChildOverride {
        @SerializedName("parent_field") public String parentField;
        @SerializedName("child_field") public String childField;
        public Boolean deleted;
        public Boolean incomplete;
    }
}
