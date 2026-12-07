package com.expenseengine.sms;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import com.expenseengine.sms.model.ParsedExpenseMessage;
import com.expenseengine.sms.model.SmsParseResult;
import com.expenseengine.sms.model.SmsRuleSet;
import java.util.Arrays;
import java.util.Date;
import java.util.List;
import org.junit.BeforeClass;
import org.junit.Test;

public class EngineTest {
    static ExpenseSmsEngine engine;
    static final Date NOW = new Date(1_742_000_000_000L); // 2025-03-15

    @BeforeClass
    public static void setUp() throws Exception {
        engine = new ExpenseSmsEngine(new InMemoryRuleStore(), 100000);
        assertTrue("bundled rules install", engine.installBundledRules());
    }

    static ParsedExpenseMessage one(String sender, String body) {
        SmsParseResult r = engine.parse(sender, body, NOW);
        assertEquals(SmsParseResult.Status.PARSED, r.status);
        return r.messages.get(0);
    }

    @Test
    public void goldenPhonePeWallet() {
        ParsedExpenseMessage m = one("PHONPE", "paid Rs 250 to Sample Shop via PhonePe wallet. wallet balance Rs 900");
        assertEquals("122002", m.patternUid);
        assertEquals("250", m.fields.get("amount"));
        assertEquals("Sample Shop", m.fields.get("pos"));
        assertEquals("900", m.fields.get("account_balance"));
    }

    @Test
    public void goldenPhonePeGeneric() {
        assertEquals("122004", one("PHONPE", "paid Rs 250 to Sample Shop via PhonePe").patternUid);
    }

    @Test
    public void senderNormalization() {
        assertEquals("122002", one("AD-PHONPE", "paid Rs 250 to Sample Shop via PhonePe wallet. wallet balance Rs 900").patternUid);
        SmsParseResult r = engine.parse("VM-PHONPE-S", "paid Rs 250 to Sample Shop via PhonePe", NOW);
        assertEquals(SmsParseResult.Status.PARSED, r.status);
        assertEquals("PHONPE", r.normalizedSender);
        assertEquals(SmsParseResult.Status.INVALID_SENDER, engine.parse("not a sender!", "x", NOW).status);
    }

    @Test
    public void rulesLoadAndCompile() throws Exception {
        SmsRuleRepository.RuleIndexes ix = engine.ruleIndexes();
        int total = 0;
        for (List<SmsRuleSet.SmsPatternRule> rules : ix.literalSenders.values()) {
            for (SmsRuleSet.SmsPatternRule rule : rules) {
                assertNotNull(rule.compiledRegex);
                total++;
            }
        }
        System.out.println("indexed rule entries=" + total + " literalSenders=" + ix.literalSenders.size()
                + " regexSenders=" + ix.regexSenders.size()
                + " uncompilableRules=" + ix.uncompilableRuleCount
                + " uncompilablePosType=" + ix.uncompilablePosTypePatternCount
                + " uncompilableSenderRegex=" + ix.uncompilableSenderRegexCount
                + " blacklistInvalid=" + ix.blacklistRegexInvalid);
        assertTrue(total > 2000);
        assertTrue("few regexes fail", ix.uncompilableRuleCount < 30);
        assertFalse(ix.blacklistRegexInvalid);
        assertNotNull(ix.blacklistPattern);
    }

    @Test
    public void badRegexIsSkippedNotFatal() throws Exception {
        String json = "{\"version\":\"2\",\"min_app_version\":\"1\",\"rules\":[{\"sender_UID\":\"1\",\"name\":\"X\",\"senders\":[\"BADBNK\"],"
                + "\"patterns\":[{\"pattern_UID\":\"1\",\"sort_UID\":\"1\",\"sms_type\":\"transaction\",\"regex\":\"(unclosed\",\"data_fields\":{}},"
                + "{\"pattern_UID\":\"2\",\"sort_UID\":\"2\",\"sms_type\":\"transaction\",\"regex\":\"paid (\\\\d+)\",\"data_fields\":{\"amount\":{\"group_id\":1}}}]}]}";
        ExpenseSmsEngine e = new ExpenseSmsEngine(new InMemoryRuleStore(), 5);
        assertTrue(e.installRemoteRules(json));
        assertEquals(1, e.ruleIndexes().uncompilableRuleCount);
        SmsParseResult r = e.parse("BADBNK", "paid 42", NOW);
        assertEquals(SmsParseResult.Status.PARSED, r.status);
        assertEquals("2", r.messages.get(0).patternUid);
    }

    @Test
    public void versionGate() throws Exception {
        InMemoryRuleStore store = new InMemoryRuleStore();
        ExpenseSmsEngine e = new ExpenseSmsEngine(store, 100000);
        assertTrue(e.installBundledRules());
        assertFalse("same version is not reinstalled", e.installBundledRules());
        assertEquals(591149, store.getInstalledVersion());
        assertFalse("min_app_version above app", new ExpenseSmsEngine(new InMemoryRuleStore(), 590).installBundledRules());
        assertEquals(SmsParseResult.Status.RULES_NOT_LOADED,
                new ExpenseSmsEngine(new InMemoryRuleStore(), 1).parse("PHONPE", "x", NOW).status);
    }

    @Test
    public void groupsAndDateFormatsCaptured() {
        // Airtel DTH 110002: date group 2 with the single format "dd-MMM".
        ParsedExpenseMessage m = one("AIRDTH", "Your digitaltv id 1234567890 is recharged. valid till 25-Mar");
        assertEquals("110002", m.patternUid);
        assertEquals(Arrays.asList("dd-MMM"), m.dateFormats);
        assertFalse(m.dateUseSmsTime);
        assertEquals("25-Mar", m.fields.get("date"));
        assertEquals("1234567890", m.groups.get(1));
        assertEquals("25-Mar", m.groups.get(2));
        assertEquals(3, m.groups.size());
        assertNotNull(m.chainingRule);
        assertEquals("0", m.fields.get("amount"));

        // use_sms_time: no formats, fields.date is the SMS epoch millis string.
        ParsedExpenseMessage p = one("PHONPE", "paid Rs 250 to Sample Shop via PhonePe");
        assertTrue(p.dateFormats.isEmpty());
        assertTrue(p.dateUseSmsTime);
        assertEquals(Long.toString(NOW.getTime()), p.fields.get("date"));

        // format-level use_sms_time (AmEx 40002).
        ParsedExpenseMessage a = one("MYAMEX", "Card ******12345 total payment of Rs 1,200.00 is due by 05/04/25");
        assertEquals("40002", a.patternUid);
        assertEquals(Arrays.asList("dd/MM/yy", "'immediately'"), a.dateFormats);
        assertEquals(Arrays.asList(false, true), a.dateFormatUseSmsTime);
        assertTrue(a.dateUseSmsTime);
    }

    @Test
    public void everyBundledDateFormatIsHandled() throws Exception {
        java.util.Set<String> distinct = new java.util.TreeSet<>();
        for (List<SmsRuleSet.SmsPatternRule> rules : engine.ruleIndexes().literalSenders.values()) {
            for (SmsRuleSet.SmsPatternRule r : rules) {
                if (r.dataFields != null && r.dataFields.date != null && r.dataFields.date.formats != null) {
                    for (SmsRuleSet.DateFormat f : r.dataFields.date.formats) {
                        distinct.add(f.format == null ? "" : f.format);
                    }
                }
            }
        }
        System.out.println("distinct date formats=" + distinct.size());
        java.time.ZoneId z = java.time.ZoneId.of("Asia/Kolkata");
        for (String f : distinct) {
            // Must never throw, whatever the input.
            com.expenseengine.sms.host.SmsDates.parse("05-Mar-25 10:20:30 pm", Arrays.asList(f), false, NOW.getTime(), z);
            com.expenseengine.sms.host.SmsDates.parse("x", Arrays.asList(f), false, NOW.getTime(), z);
        }
        assertTrue(distinct.size() > 100);
    }

    @Test
    public void perfSanity() {
        String[] bodies = {
            "paid Rs 250 to Sample Shop via PhonePe wallet. wallet balance Rs 900",
            "paid Rs 250 to Sample Shop via PhonePe",
            "Your digitaltv id 1234567890 is recharged. valid till 25-Mar",
            "totally unrelated text that matches nothing at all"};
        String[] senders = {"PHONPE", "AD-PHONPE", "AIRDTH", "PHONPE"};
        engine.parse("PHONPE", bodies[0], NOW); // warm up
        long t0 = System.nanoTime();
        for (int i = 0; i < 1000; i++) {
            engine.parse(senders[i % 4], bodies[i % 4], NOW);
        }
        long ms = (System.nanoTime() - t0) / 1_000_000;
        System.out.println("parsed 1000 messages in " + ms + " ms");
    }
}
