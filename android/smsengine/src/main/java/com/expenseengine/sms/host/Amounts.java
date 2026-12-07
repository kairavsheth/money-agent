package com.expenseengine.sms.host;

import java.util.regex.Pattern;

/** Exact money parsing for captured amount strings (no floating point anywhere). */
public final class Amounts {
    private static final Pattern LEADING_CURRENCY = Pattern.compile("(?i)^(?:rs\\.?|inr|\\u20b9)\\s*");
    private static final Pattern TRAILING_NOISE = Pattern.compile("(?:/-|-)$");
    private static final int MAX_INTEGER_DIGITS = 15;

    private Amounts() {}

    /**
     * Parses e.g. {@code "1,23,456.78"}, {@code "Rs. 250"}, {@code ".50"}, {@code "250."} into paise.
     * Returns null for null/blank/garbage, negative values, or more than two decimal places.
     */
    public static Long toPaise(String raw) {
        if (raw == null) {
            return null;
        }
        String s = raw.trim();
        s = LEADING_CURRENCY.matcher(s).replaceFirst("");
        s = TRAILING_NOISE.matcher(s).replaceFirst("");
        s = s.replace(",", "").replaceAll("\\s+", "");
        if (s.isEmpty()) {
            return null;
        }
        int dot = s.indexOf('.');
        if (dot != s.lastIndexOf('.')) {
            return null;
        }
        String whole = dot < 0 ? s : s.substring(0, dot);
        String frac = dot < 0 ? "" : s.substring(dot + 1);
        if (!isDigits(whole) || !isDigits(frac) || (whole.isEmpty() && frac.isEmpty())) {
            return null;
        }
        if (frac.length() > 2 || whole.length() > MAX_INTEGER_DIGITS) {
            return null;
        }
        while (frac.length() < 2) {
            frac += "0";
        }
        long rupees = whole.isEmpty() ? 0L : Long.parseLong(whole);
        return rupees * 100L + Long.parseLong(frac);
    }

    private static boolean isDigits(String s) {
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            if (c < '0' || c > '9') {
                return false;
            }
        }
        return true;
    }
}
