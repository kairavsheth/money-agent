package com.expenseengine.sms.host;

import java.time.DateTimeException;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.util.ArrayList;
import java.util.List;
import java.util.Locale;

/**
 * Resolves a rule's date into a {@link LocalDate}, following the recovered engine's order:
 * field-level use_sms_time wins, otherwise formats are tried in order (a format flagged
 * use_sms_time, or one with no date fields such as {@code 'immediate'}, stands for "use the SMS
 * time"), and if nothing parses the SMS time is used and flagged.
 *
 * <p>Format strings are SimpleDateFormat patterns, interpreted here by a small tolerant parser:
 * English, case-insensitive month/day names; {@code yy} -> 2000+yy; 3+ letter month patterns
 * accept full or abbreviated names; runs of whitespace match any whitespace; trailing text after
 * the pattern is ignored (as {@code SimpleDateFormat.parse(String)} does); a pattern without a
 * year takes the year that puts the date on or before the SMS date. Time-of-day parts are
 * consumed but not returned (result is a date only).
 */
public final class SmsDates {
    private SmsDates() {}

    public static final class Result {
        public final LocalDate date;
        /** True when the date came from the SMS time rather than being parsed from the message text. */
        public final boolean fellBack;

        Result(LocalDate date, boolean fellBack) {
            this.date = date;
            this.fellBack = fellBack;
        }

        @Override
        public String toString() {
            return date + (fellBack ? " (sms time)" : "");
        }
    }

    public static Result parse(
            String raw, List<String> formats, boolean useSmsTime, long smsEpochMillis, ZoneId zone) {
        return parse(raw, formats, null, useSmsTime, smsEpochMillis, zone);
    }

    /**
     * @param formatUseSmsTime per-format use_sms_time flags parallel to {@code formats}
     *                         (ParsedExpenseMessage.dateFormatUseSmsTime), or null for none
     */
    public static Result parse(
            String raw, List<String> formats, List<Boolean> formatUseSmsTime,
            boolean useSmsTime, long smsEpochMillis, ZoneId zone) {
        LocalDate smsDate = Instant.ofEpochMilli(smsEpochMillis).atZone(zone).toLocalDate();
        if (raw != null && useSmsTime && isEpochMillis(raw)) {
            try {
                return new Result(Instant.ofEpochMilli(Long.parseLong(raw)).atZone(zone).toLocalDate(), true);
            } catch (NumberFormatException | DateTimeException ignored) {
                // fall through
            }
        }
        if (raw == null || raw.trim().isEmpty()) {
            return new Result(smsDate, true);
        }
        if (formats != null) {
            for (int i = 0; i < formats.size(); i++) {
                if (formatUseSmsTime != null && i < formatUseSmsTime.size()
                        && Boolean.TRUE.equals(formatUseSmsTime.get(i))) {
                    return new Result(smsDate, true);
                }
                Outcome outcome = tryFormat(raw, formats.get(i), smsDate);
                if (outcome == NO_DATE_FIELDS) {
                    return new Result(smsDate, true);
                }
                if (outcome.date != null) {
                    return new Result(outcome.date, false);
                }
            }
        }
        return new Result(smsDate, true);
    }

    private static boolean isEpochMillis(String raw) {
        if (raw.length() < 12 || raw.length() > 15) {
            return false;
        }
        for (int i = 0; i < raw.length(); i++) {
            char c = raw.charAt(i);
            if (c < '0' || c > '9') {
                return false;
            }
        }
        return true;
    }

    // ---- pattern parsing -------------------------------------------------------------------

    private static final class Outcome {
        final LocalDate date;

        Outcome(LocalDate date) {
            this.date = date;
        }
    }

    private static final Outcome FAILED = new Outcome(null);
    private static final Outcome NO_DATE_FIELDS = new Outcome(null);

    private static final String[] MONTHS = {
        "january", "february", "march", "april", "may", "june", "july",
        "august", "september", "october", "november", "december"};
    private static final String[] DAYS = {
        "monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"};

    private static Outcome tryFormat(String raw, String pattern, LocalDate smsDate) {
        if (pattern == null) {
            return NO_DATE_FIELDS;
        }
        List<String[]> tokens = tokenize(pattern); // {kind, text}; kind: L literal, W space, F field
        boolean hasDay = false;
        boolean hasMonth = false;
        for (String[] t : tokens) {
            if (t[0].equals("F")) {
                char c = t[1].charAt(0);
                hasDay |= c == 'd';
                hasMonth |= c == 'M';
            }
        }
        if (!hasDay && !hasMonth) {
            boolean anyField = false;
            for (String[] t : tokens) {
                anyField |= t[0].equals("F") && t[1].charAt(0) == 'y';
            }
            if (!anyField) {
                return NO_DATE_FIELDS;
            }
        }
        String in = raw.trim();
        int pos = 0;
        int day = -1;
        int month = -1;
        int year = -1;
        for (String[] t : tokens) {
            String kind = t[0];
            String text = t[1];
            if (kind.equals("W")) {
                int start = pos;
                while (pos < in.length() && Character.isWhitespace(in.charAt(pos))) {
                    pos++;
                }
                if (pos == start) {
                    return FAILED;
                }
            } else if (kind.equals("L")) {
                if (!in.regionMatches(true, pos, text, 0, text.length())) {
                    return FAILED;
                }
                pos += text.length();
            } else {
                char c = text.charAt(0);
                int count = text.length();
                if (c == 'M' && count >= 3) {
                    int[] r = readMonthName(in, pos);
                    if (r == null) {
                        return FAILED;
                    }
                    month = r[0];
                    pos = r[1];
                } else if (c == 'E') {
                    int end = pos;
                    while (end < in.length() && Character.isLetter(in.charAt(end))) {
                        end++;
                    }
                    if (!matchesName(in.substring(pos, end), DAYS)) {
                        return FAILED;
                    }
                    pos = end;
                } else if (c == 'a') {
                    int end = pos;
                    while (end < in.length() && Character.isLetter(in.charAt(end))) {
                        end++;
                    }
                    String w = in.substring(pos, end).toLowerCase(Locale.ROOT);
                    if (!w.equals("am") && !w.equals("pm")) {
                        return FAILED;
                    }
                    pos = end;
                } else if ("dMyHhmsSkK".indexOf(c) >= 0) {
                    int max = c == 'y' ? 4 : (c == 'S' ? 3 : 2);
                    int end = pos;
                    while (end < in.length() && end - pos < max && Character.isDigit(in.charAt(end))) {
                        end++;
                    }
                    if (end == pos) {
                        return FAILED;
                    }
                    int value = Integer.parseInt(in.substring(pos, end));
                    int digits = end - pos;
                    pos = end;
                    if (c == 'd') {
                        day = value;
                    } else if (c == 'M') {
                        month = value;
                    } else if (c == 'y') {
                        year = digits <= 2 ? 2000 + value : value;
                    }
                } else {
                    // Unknown letter field (z, Z, ...): consume a letter run.
                    int end = pos;
                    while (end < in.length() && Character.isLetter(in.charAt(end))) {
                        end++;
                    }
                    if (end == pos) {
                        return FAILED;
                    }
                    pos = end;
                }
            }
        }
        if (day < 0 || month < 0) {
            return FAILED;
        }
        try {
            if (year >= 0) {
                return new Outcome(LocalDate.of(year, month, day));
            }
            LocalDate candidate = LocalDate.of(smsDate.getYear(), month, day);
            if (candidate.isAfter(smsDate)) {
                candidate = LocalDate.of(smsDate.getYear() - 1, month, day);
            }
            return new Outcome(candidate);
        } catch (DateTimeException e) {
            return FAILED;
        }
    }

    private static boolean matchesName(String word, String[] names) {
        String w = word.toLowerCase(Locale.ROOT);
        if (w.length() < 3) {
            return false;
        }
        for (String name : names) {
            if (name.startsWith(w)) {
                return true;
            }
        }
        return false;
    }

    /** Returns {month 1..12, newPos} or null. Accepts full names and 3+ letter prefixes ("Sept"). */
    private static int[] readMonthName(String in, int pos) {
        int end = pos;
        while (end < in.length() && Character.isLetter(in.charAt(end))) {
            end++;
        }
        String w = in.substring(pos, end).toLowerCase(Locale.ROOT);
        if (w.length() < 3) {
            return null;
        }
        for (int i = 0; i < MONTHS.length; i++) {
            if (MONTHS[i].startsWith(w)) {
                return new int[] {i + 1, end};
            }
        }
        return null;
    }

    private static List<String[]> tokenize(String pattern) {
        List<String[]> out = new ArrayList<>();
        int i = 0;
        int n = pattern.length();
        while (i < n) {
            char c = pattern.charAt(i);
            if (c == '\'') {
                if (i + 1 < n && pattern.charAt(i + 1) == '\'') {
                    out.add(new String[] {"L", "'"});
                    i += 2;
                    continue;
                }
                StringBuilder lit = new StringBuilder();
                i++;
                while (i < n) {
                    char d = pattern.charAt(i);
                    if (d == '\'') {
                        if (i + 1 < n && pattern.charAt(i + 1) == '\'') {
                            lit.append('\'');
                            i += 2;
                            continue;
                        }
                        i++;
                        break;
                    }
                    lit.append(d);
                    i++;
                }
                if (lit.length() > 0) {
                    out.add(new String[] {"L", lit.toString()});
                }
            } else if (Character.isWhitespace(c)) {
                while (i < n && Character.isWhitespace(pattern.charAt(i))) {
                    i++;
                }
                out.add(new String[] {"W", " "});
            } else if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
                int j = i;
                while (j < n && pattern.charAt(j) == c) {
                    j++;
                }
                out.add(new String[] {"F", pattern.substring(i, j)});
                i = j;
            } else {
                out.add(new String[] {"L", String.valueOf(c)});
                i++;
            }
        }
        return out;
    }
}
