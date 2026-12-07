package com.expenseengine.sms.chain;

import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;

/** What the host should do after chaining a message. All "Boolean" members are null when untouched. */
public final class ChainOutcome {
    /** The parent the message chained to, or null when no parent matched (or no chaining rule). */
    public final ChainCandidate matchedParent;
    /** True when the child had a chaining rule (so a null parent means "no match", not "n/a"). */
    public final boolean chainingApplied;
    /** Field updates for the parent. Reserved: no rule in the bundled rules.json produces any. */
    public final Map<String, String> parentFieldUpdates;
    /** child_field -> value copied from the parent (e.g. amount, pan, pos, contact). */
    public final Map<String, String> childFieldUpdates;
    public final Boolean parentDeleted;
    public final Boolean parentIncomplete;
    public final Boolean childDeleted;
    public final Boolean childIncomplete;

    ChainOutcome(ChainCandidate matchedParent, boolean chainingApplied,
                 Map<String, String> parentFieldUpdates, Map<String, String> childFieldUpdates,
                 Boolean parentDeleted, Boolean parentIncomplete,
                 Boolean childDeleted, Boolean childIncomplete) {
        this.matchedParent = matchedParent;
        this.chainingApplied = chainingApplied;
        this.parentFieldUpdates = Collections.unmodifiableMap(new LinkedHashMap<>(parentFieldUpdates));
        this.childFieldUpdates = Collections.unmodifiableMap(new LinkedHashMap<>(childFieldUpdates));
        this.parentDeleted = parentDeleted;
        this.parentIncomplete = parentIncomplete;
        this.childDeleted = childDeleted;
        this.childIncomplete = childIncomplete;
    }

    public boolean matched() {
        return matchedParent != null;
    }
}
