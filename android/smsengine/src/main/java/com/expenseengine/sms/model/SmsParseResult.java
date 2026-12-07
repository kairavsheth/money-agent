package com.expenseengine.sms.model;

import java.util.Collections;
import java.util.List;

/** Result status makes unknown and blacklisted messages explicit to the caller. */
public final class SmsParseResult {
    public enum Status { PARSED, UNMATCHED, BLACKLISTED_OR_OTP, INVALID_SENDER, RULES_NOT_LOADED }

    public final Status status;
    public final String normalizedSender;
    public final List<ParsedExpenseMessage> messages;

    public SmsParseResult(Status status, String normalizedSender, List<ParsedExpenseMessage> messages) {
        this.status = status;
        this.normalizedSender = normalizedSender;
        this.messages = Collections.unmodifiableList(messages);
    }
}
