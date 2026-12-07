package com.expenseengine.sms.chain;

/**
 * A previously stored transaction/event that a new message may chain onto (its "parent").
 * Implemented by the host over its own storage.
 *
 * <p>The host decides the candidate window it passes to {@link ChainingExecutor#apply}: typically
 * rows from the same sender/institution (and account) within the last N days (the largest rule
 * window in rules.json is 2 days for dates, but amount/pan matches carry no window, so pick
 * something like 7 days). The executor never queries anything itself.
 */
public interface ChainCandidate {
    /**
     * Field value by the names rules use: {@code pan, amount, note, pnr, name, event_location,
     * event_info, contact, transaction_type, pos, deleted ("true"/"false"), pattern_UID}, ...
     * Return null when the candidate has no value. {@code amount} may be in any format
     * {@link com.expenseengine.sms.host.Amounts#toPaise} accepts.
     */
    String get(String field);

    /** Epoch millis for the time fields {@code date} and {@code sms_time}; null when unknown. */
    Long getTimeMillis(String field);
}
