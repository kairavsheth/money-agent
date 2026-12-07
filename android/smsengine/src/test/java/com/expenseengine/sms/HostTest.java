package com.expenseengine.sms;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import com.expenseengine.sms.host.Amounts;
import com.expenseengine.sms.host.Direction;
import com.expenseengine.sms.host.DirectionResult;
import com.expenseengine.sms.host.DirectionSource;
import com.expenseengine.sms.host.DirectionTable;
import com.expenseengine.sms.host.SmsDates;
import com.expenseengine.sms.model.ParsedExpenseMessage;
import java.time.LocalDate;
import java.time.ZoneId;
import java.util.Arrays;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;
import org.junit.Test;

public class HostTest {
    static ParsedExpenseMessage msg(String smsType, String txnType, Boolean income) {
        Map<String, Boolean> flags = new LinkedHashMap<>();
        if (income != null) flags.put("income", income);
        return new ParsedExpenseMessage("S", "S", "I", "1", "1", smsType, "bank", txnType, null, null,
                Collections.emptyMap(), flags, Collections.emptyList(), Collections.emptyList(),
                false, Collections.emptyList(), null, null);
    }

    @Test
    public void directionConvenienceAndStatementPreFilter() {
        assertEquals(new DirectionResult(Direction.NOT_TRANSACTION, DirectionSource.TABLE),
                DirectionTable.of(msg("statement", "credit", null), "Rs 5 credited"));
        assertEquals(new DirectionResult(Direction.CR, DirectionSource.TABLE),
                DirectionTable.of(msg("transaction", "upi", true), "x"));
        assertEquals(new DirectionResult(Direction.CR, DirectionSource.KEYWORD),
                DirectionTable.of(msg("transaction", null, null), "Rs 5 CREDITED"));
        assertEquals(new DirectionResult(Direction.DR, DirectionSource.FALLBACK),
                DirectionTable.of(msg("transaction", null, false), "uncredited"));
    }

    @Test
    public void amounts() {
        assertEquals(Long.valueOf(12345678L), Amounts.toPaise("1,23,456.78"));
        assertEquals(Long.valueOf(25000L), Amounts.toPaise("250"));
        assertEquals(Long.valueOf(25050L), Amounts.toPaise("250.5"));
        assertEquals(Long.valueOf(50L), Amounts.toPaise(".50"));
        assertEquals(Long.valueOf(25000L), Amounts.toPaise("250."));
        assertEquals(Long.valueOf(25000L), Amounts.toPaise("Rs. 250"));
        assertEquals(Long.valueOf(25000L), Amounts.toPaise("INR 250.00"));
        assertEquals(Long.valueOf(25000L), Amounts.toPaise("₹ 250"));
        assertEquals(Long.valueOf(25000L), Amounts.toPaise(" rs250 "));
        assertEquals(Long.valueOf(0L), Amounts.toPaise("0"));
        assertEquals(Long.valueOf(99999999999999900L), Amounts.toPaise("999999999999999"));
        assertNull(Amounts.toPaise(null));
        assertNull(Amounts.toPaise(""));
        assertNull(Amounts.toPaise("abc"));
        assertNull(Amounts.toPaise("-250"));
        assertNull(Amounts.toPaise("250.123"));
        assertNull(Amounts.toPaise("1.2.3"));
        assertNull(Amounts.toPaise("."));
        assertNull(Amounts.toPaise("12a"));
        assertNull(Amounts.toPaise("1234567890123456789"));
    }

    static final ZoneId IST = ZoneId.of("Asia/Kolkata");
    static final long SMS = LocalDate.of(2025, 3, 15).atTime(12, 0).atZone(IST).toInstant().toEpochMilli();

    static LocalDate d(String raw, String... formats) {
        return SmsDates.parse(raw, Arrays.asList(formats), false, SMS, IST).date;
    }

    @Test
    public void smsDates() {
        assertEquals(LocalDate.of(2025, 3, 5), d("05-03-25", "dd-MM-yy"));
        assertEquals(LocalDate.of(2025, 3, 5), d("05/03/2025", "dd/MM/yy"));
        assertEquals(LocalDate.of(2025, 3, 5), d("5-mar-25", "dd-MMM-yy"));
        assertEquals(LocalDate.of(2025, 3, 5), d("05 MARCH 25", "dd MMMMM yy"));
        assertEquals(LocalDate.of(2025, 3, 5), d("05-Mar-25 10:15:30 pm", "dd-MMM-yy hh:mm:ss a"));
        assertEquals(LocalDate.of(2025, 3, 5), d("25-03-05 10:15", "yy-MM-dd HH:mm"));
        assertEquals(LocalDate.of(2025, 3, 5), d("20250305", "yyyyMMdd"));
        assertEquals(LocalDate.of(2025, 3, 5), d("05Mar25", "ddMMMyy"));
        assertEquals(LocalDate.of(2025, 3, 5), d("5th March", "dd'th' MMMMM"));
        assertEquals(LocalDate.of(2025, 3, 5), d("05-03-25 at 10:20:30", "dd-MM-yy 'at' HH:mm:ss"));
        // second format wins when the first does not parse
        assertEquals(LocalDate.of(2025, 3, 5), d("2025-03-05", "dd/MM/yy", "yyyy-MM-dd"));
        // no year: on/before the SMS date
        assertEquals(LocalDate.of(2025, 3, 10), d("10-Mar", "dd-MMM"));
        assertEquals(LocalDate.of(2024, 12, 25), d("25-Dec", "dd-MMM"));
        assertEquals(LocalDate.of(2025, 3, 15), d("15/03", "dd/MM"));
        // invalid dates are not lenient
        SmsDates.Result bad = SmsDates.parse("31-02-25", Arrays.asList("dd-MM-yy"), false, SMS, IST);
        assertTrue(bad.fellBack);
        assertEquals(LocalDate.of(2025, 3, 15), bad.date);
    }

    @Test
    public void smsDateFallbacks() {
        // epoch millis string from use_sms_time
        long other = LocalDate.of(2025, 1, 2).atTime(9, 0).atZone(IST).toInstant().toEpochMilli();
        SmsDates.Result r = SmsDates.parse(Long.toString(other), Collections.emptyList(), true, SMS, IST);
        assertEquals(LocalDate.of(2025, 1, 2), r.date);
        assertTrue(r.fellBack);
        // use_sms_time with no capture
        assertEquals(LocalDate.of(2025, 3, 15), SmsDates.parse(null, Collections.emptyList(), true, SMS, IST).date);
        // sentinel formats
        SmsDates.Result s = SmsDates.parse("immediate", Arrays.asList("dd/MM/yy", "'immediately'"), false, SMS, IST);
        assertTrue(s.fellBack);
        assertEquals(LocalDate.of(2025, 3, 15), s.date);
        // per-format flag
        SmsDates.Result f = SmsDates.parse("whatever", Arrays.asList("dd/MM/yy", "dd-MM-yy"), Arrays.asList(false, true), true, SMS, IST);
        assertTrue(f.fellBack);
        assertFalse(SmsDates.parse("05-03-25", Arrays.asList("dd-MM-yy"), false, SMS, IST).fellBack);
    }
}
