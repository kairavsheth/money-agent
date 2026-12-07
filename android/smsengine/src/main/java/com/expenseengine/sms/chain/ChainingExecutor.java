package com.expenseengine.sms.chain;

import com.expenseengine.sms.host.Amounts;
import com.expenseengine.sms.model.ChainingRule;
import com.expenseengine.sms.model.ParsedExpenseMessage;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/**
 * Pure evaluator for {@code data_fields.chaining_rule}: picks the parent among host-supplied
 * candidates and computes the overrides to apply. No I/O, no state.
 *
 * <h3>Semantics</h3>
 * (The recovered original only converts the JSON into runtime criteria — xf.c h/i/j — and the
 * code that evaluates them against stored rows was not recovered, so evaluation below is
 * inferred from the criteria shapes; see smsengine/README.md.)
 * <ul>
 *   <li>A candidate is a match when <b>every</b> {@code parent_selection} criterion holds.</li>
 *   <li>{@code exact}/{@code contains} with a child side compare candidate.get(parent_field) with
 *       the child's value: {@code amount} by paise, {@code pnr} after edge-punctuation trim,
 *       otherwise trimmed case-insensitive equality ({@code contains}: parent value contains child
 *       value). A missing value on either side fails the criterion.</li>
 *   <li>Child value: {@code child_field.value} literal; else {@code group_id >= 0} the child's regex
 *       group; else {@code child_field.field} the child's parsed field of that name ({@code sms_time}
 *       is the SMS epoch millis).</li>
 *   <li>{@code delta}: |candidate time(parent_field) - child time| &lt;= match_value ms, where
 *       parent_field is {@code date} or {@code sms_time}. The child's {@code date} time is supplied
 *       by the host (it owns date parsing).</li>
 *   <li>Without a child side, only {@code parent_field} {@code deleted} / {@code pattern_UID} occur
 *       (original filter codes: contains=INCLUDE, exact=ONLY, none=EXCLUDE): {@code none} excludes
 *       deleted parents / parents with the child's own pattern_UID, {@code exact} requires them,
 *       {@code contains} imposes no constraint.</li>
 *   <li>Several matches: the most recent by sms_time, else date; ties keep the first in list order.
 *       An empty parent_selection matches nothing.</li>
 *   <li>On a match: parent_match.parent_override sets parent deleted/incomplete;
 *       parent_match.child_override copies parent_field -> child_field or sets child deleted /
 *       incomplete. No match: parent_nomatch.child_override applies to the child.</li>
 * </ul>
 */
public final class ChainingExecutor {
    private ChainingExecutor() {}

    private static final ChainOutcome NOT_APPLICABLE = new ChainOutcome(
            null, false, Collections.emptyMap(), Collections.emptyMap(), null, null, null, null);

    /**
     * @param child           parsed message; chaining only runs if it carries a chainingRule
     * @param childDateMillis the child's resolved date as epoch millis (for {@code delta} on
     *                        {@code date}); may be null
     * @param parents         candidate window chosen by the host
     */
    public static ChainOutcome apply(ParsedExpenseMessage child, Long childDateMillis, List<? extends ChainCandidate> parents) {
        ChainingRule rule = child.chainingRule;
        if (rule == null) {
            return NOT_APPLICABLE;
        }
        ChainCandidate best = null;
        long bestTime = Long.MIN_VALUE;
        if (rule.parentSelection != null && !rule.parentSelection.isEmpty() && parents != null) {
            for (ChainCandidate candidate : parents) {
                if (!matches(rule, child, childDateMillis, candidate)) {
                    continue;
                }
                long time = recency(candidate);
                if (best == null || time > bestTime) {
                    best = candidate;
                    bestTime = time;
                }
            }
        }

        Map<String, String> parentUpdates = new LinkedHashMap<>();
        Map<String, String> childUpdates = new LinkedHashMap<>();
        Boolean parentDeleted = null;
        Boolean parentIncomplete = null;
        Boolean childDeleted = null;
        Boolean childIncomplete = null;
        if (best != null) {
            ChainingRule.ParentMatch match = rule.parentMatch;
            if (match != null) {
                if (match.parentOverride != null) {
                    for (ChainingRule.ParentOverride o : match.parentOverride) {
                        if (o.deleted != null) parentDeleted = o.deleted;
                        if (o.incomplete != null) parentIncomplete = o.incomplete;
                    }
                }
                if (match.childOverride != null) {
                    for (ChainingRule.ChildOverride o : match.childOverride) {
                        if (o.parentField != null && o.childField != null) {
                            String value = best.get(o.parentField);
                            if (value != null) childUpdates.put(o.childField, value);
                        }
                        if (o.deleted != null) childDeleted = o.deleted;
                        if (o.incomplete != null) childIncomplete = o.incomplete;
                    }
                }
            }
        } else if (rule.parentNoMatch != null && rule.parentNoMatch.childOverride != null) {
            for (ChainingRule.ChildOverride o : rule.parentNoMatch.childOverride) {
                if (o.deleted != null) childDeleted = o.deleted;
                if (o.incomplete != null) childIncomplete = o.incomplete;
            }
        }
        return new ChainOutcome(best, true, parentUpdates, childUpdates,
                parentDeleted, parentIncomplete, childDeleted, childIncomplete);
    }

    private static long recency(ChainCandidate c) {
        Long t = c.getTimeMillis("sms_time");
        if (t == null) t = c.getTimeMillis("date");
        return t == null ? Long.MIN_VALUE + 1 : t;
    }

    private static boolean matches(ChainingRule rule, ParsedExpenseMessage child, Long childDateMillis, ChainCandidate parent) {
        for (ChainingRule.ParentSelection s : rule.parentSelection) {
            if (!criterionHolds(s, child, childDateMillis, parent)) {
                return false;
            }
        }
        return true;
    }

    private static boolean criterionHolds(ChainingRule.ParentSelection s, ParsedExpenseMessage child,
                                          Long childDateMillis, ChainCandidate parent) {
        String field = s.parentField;
        String type = s.matchType == null ? "" : s.matchType;
        if (field == null) {
            return false;
        }
        if (type.equals("delta")) {
            Long parentTime = parent.getTimeMillis(field);
            Long childTime = field.equals("sms_time") ? child.smsTimeMillis : childDateMillis;
            if (parentTime == null || childTime == null || s.matchValue == null) {
                return false;
            }
            return Math.abs(parentTime - childTime) <= s.matchValue;
        }
        if (field.equals("deleted")) {
            boolean parentDeleted = "true".equalsIgnoreCase(parent.get("deleted"));
            return flagFilter(type, parentDeleted);
        }
        if (field.equals("pattern_UID")) {
            String own = child.patternUid;
            boolean same = own != null && own.equals(parent.get("pattern_UID"));
            return flagFilter(type, same);
        }
        if (!type.equals("exact") && !type.equals("contains")) {
            return false;
        }
        String childValue = childValue(s, child);
        String parentValue = parent.get(field);
        if (childValue == null || parentValue == null) {
            return false;
        }
        if (field.equals("amount")) {
            Long a = Amounts.toPaise(childValue);
            Long b = Amounts.toPaise(parentValue);
            if (a != null && b != null) {
                return a.longValue() == b.longValue();
            }
        } else if (field.equals("pnr")) {
            childValue = trimEdge(childValue);
            parentValue = trimEdge(parentValue);
        }
        childValue = childValue.trim().toLowerCase(Locale.ROOT);
        parentValue = parentValue.trim().toLowerCase(Locale.ROOT);
        if (type.equals("exact")) {
            return childValue.equals(parentValue);
        }
        return !childValue.isEmpty() && parentValue.contains(childValue);
    }

    /** contains = include (no constraint), exact = only, none = exclude. */
    private static boolean flagFilter(String type, boolean property) {
        switch (type) {
            case "exact": return property;
            case "none": return !property;
            case "contains": return true;
            default: return false;
        }
    }

    private static String childValue(ChainingRule.ParentSelection s, ParsedExpenseMessage child) {
        ChainingRule.ChildField cf = s.childField;
        if (cf == null) {
            return null;
        }
        if (cf.groupId != null && cf.groupId >= 0) {
            return cf.groupId < child.groups.size() ? child.groups.get(cf.groupId) : null;
        }
        if (cf.field != null) {
            if (cf.field.equals("sms_time")) {
                return child.smsTimeMillis == null ? null : Long.toString(child.smsTimeMillis);
            }
            return child.fields.get(cf.field);
        }
        return cf.value;
    }

    private static String trimEdge(String value) {
        return value.replaceAll("(?i)[^a-z0-9\\)\\]]*$", "").replaceAll("(?i)^[^a-z0-9\\)\\]]*", "");
    }
}
