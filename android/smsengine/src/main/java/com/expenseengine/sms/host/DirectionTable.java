package com.expenseengine.sms.host;

import com.expenseengine.sms.model.ParsedExpenseMessage;
import com.google.gson.JsonArray;
import com.google.gson.JsonElement;
import com.google.gson.JsonObject;
import com.google.gson.JsonParser;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.nio.charset.StandardCharsets;
import java.util.HashMap;
import java.util.HashSet;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Maps a transaction type, income flag and SMS body to a direction, exactly as the protocol's
 * {@code direction_table.json} says (bundled copy on the classpath; a test keeps it byte-identical
 * to {@code protocol/direction_table.json}).
 *
 * <ol>
 *   <li>Listed type: table result (source TABLE). income==true overrides to CR (TABLE) unless the
 *       table result is NOT_TRANSACTION. income false/absent changes nothing.</li>
 *   <li>Null or unlisted type: income==true -> CR/TABLE; otherwise keyword inference on the body
 *       (case-insensitive whole words, a word being a run of letters): only cr keywords -> CR/KEYWORD,
 *       only dr -> DR/KEYWORD, neither or both -> DR/FALLBACK.</li>
 * </ol>
 */
public final class DirectionTable {
    private static final Map<String, Direction> TYPES = new HashMap<>();
    private static final Set<String> CR_WORDS = new HashSet<>();
    private static final Set<String> DR_WORDS = new HashSet<>();
    private static final Pattern WORD = Pattern.compile("\\p{L}+");

    static {
        try (InputStream in = DirectionTable.class.getResourceAsStream("/direction_table.json")) {
            if (in == null) throw new IllegalStateException("direction_table.json missing from classpath");
            JsonObject root = JsonParser.parseReader(new InputStreamReader(in, StandardCharsets.UTF_8))
                    .getAsJsonObject();
            for (Map.Entry<String, JsonElement> e : root.getAsJsonObject("types").entrySet()) {
                TYPES.put(e.getKey(), parse(e.getValue().getAsString()));
            }
            JsonObject inf = root.getAsJsonObject("inference");
            words(inf.getAsJsonArray("cr"), CR_WORDS);
            words(inf.getAsJsonArray("dr"), DR_WORDS);
        } catch (IOException e) {
            throw new IllegalStateException(e);
        }
    }

    private DirectionTable() {}

    private static void words(JsonArray a, Set<String> out) {
        for (JsonElement e : a) out.add(e.getAsString().toLowerCase(Locale.ROOT));
    }

    private static Direction parse(String s) {
        switch (s) {
            case "cr": return Direction.CR;
            case "dr": return Direction.DR;
            case "notTransaction": return Direction.NOT_TRANSACTION;
            default: throw new IllegalStateException("unknown direction in table: " + s);
        }
    }

    public static DirectionResult of(String transactionType, Boolean incomeFlag, String body) {
        Direction listed = transactionType == null ? null : TYPES.get(transactionType);
        boolean income = Boolean.TRUE.equals(incomeFlag);
        if (listed != null) {
            if (listed == Direction.NOT_TRANSACTION) return new DirectionResult(listed, DirectionSource.TABLE);
            return new DirectionResult(income ? Direction.CR : listed, DirectionSource.TABLE);
        }
        if (income) return new DirectionResult(Direction.CR, DirectionSource.TABLE);
        boolean cr = false, dr = false;
        if (body != null) {
            Matcher m = WORD.matcher(body);
            while (m.find()) {
                String w = m.group().toLowerCase(Locale.ROOT);
                if (CR_WORDS.contains(w)) cr = true;
                if (DR_WORDS.contains(w)) dr = true;
            }
        }
        if (cr && !dr) return new DirectionResult(Direction.CR, DirectionSource.KEYWORD);
        if (dr && !cr) return new DirectionResult(Direction.DR, DirectionSource.KEYWORD);
        return new DirectionResult(Direction.DR, DirectionSource.FALLBACK);
    }

    /**
     * Convenience for a parsed message. smsType {@code statement} -> NOT_TRANSACTION/TABLE is a
     * phone-side pre-filter outside the protocol contract.
     */
    public static DirectionResult of(ParsedExpenseMessage message, String body) {
        if ("statement".equalsIgnoreCase(message.smsType)) {
            return new DirectionResult(Direction.NOT_TRANSACTION, DirectionSource.TABLE);
        }
        return of(message.transactionType, message.flags.get("income"), body);
    }
}
