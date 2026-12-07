package com.expenseengine.sms;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;

import com.expenseengine.sms.chain.ChainCandidate;
import com.expenseengine.sms.chain.ChainOutcome;
import com.expenseengine.sms.chain.ChainingExecutor;
import com.expenseengine.sms.model.ParsedExpenseMessage;
import com.expenseengine.sms.model.SmsParseResult;
import com.expenseengine.sms.model.SmsRuleSet;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Date;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import org.junit.BeforeClass;
import org.junit.Test;

public class ChainingTest {
    static ExpenseSmsEngine engine;
    static final Date NOW = new Date(1_742_000_000_000L);

    static final class Txn implements ChainCandidate {
        final Map<String, String> f = new HashMap<>();
        final Map<String, Long> t = new HashMap<>();

        Txn with(String k, String v) { f.put(k, v); return this; }
        Txn time(String k, long v) { t.put(k, v); return this; }
        @Override public String get(String field) { return f.get(field); }
        @Override public Long getTimeMillis(String field) { return t.get(field); }
    }

    @BeforeClass
    public static void setUp() throws Exception {
        engine = new ExpenseSmsEngine(new InMemoryRuleStore(), 100000);
        engine.installBundledRules();
    }

    static ParsedExpenseMessage parse(String sender, String body) {
        SmsParseResult r = engine.parse(sender, body, NOW);
        assertEquals(SmsParseResult.Status.PARSED, r.status);
        return r.messages.get(0);
    }

    @Test
    public void allChainingRulesAreTyped() throws Exception {
        int n = 0;
        for (List<SmsRuleSet.SmsPatternRule> rules : engine.ruleIndexes().literalSenders.values()) {
            for (SmsRuleSet.SmsPatternRule r : rules) {
                if (r.dataFields != null && r.dataFields.chainingRule != null) {
                    assertNotNull(r.dataFields.chainingRule.parentSelection);
                    n++;
                }
            }
        }
        assertTrue(n >= 82);
    }

    // Airtel DTH 110002: parent by pan(exact), not deleted, different pattern. Match: parent deleted,
    // child.amount <- parent.amount. No match: child deleted.
    static final String DTH = "Your digitaltv id 1234567890 is recharged. valid till 25-Mar";

    @Test
    public void airtelDthMatch() {
        ParsedExpenseMessage child = parse("AIRDTH", DTH);
        Txn older = new Txn().with("pan", "1234567890").with("amount", "499.00").with("deleted", "false")
                .with("pattern_UID", "999").time("sms_time", 1000L);
        Txn newer = new Txn().with("pan", "1234567890").with("amount", "599.00").with("deleted", "false")
                .with("pattern_UID", "999").time("sms_time", 2000L);
        Txn otherPan = new Txn().with("pan", "5555555555").with("amount", "1.00").with("deleted", "false")
                .with("pattern_UID", "999").time("sms_time", 3000L);
        Txn deleted = new Txn().with("pan", "1234567890").with("amount", "9.00").with("deleted", "true")
                .with("pattern_UID", "999").time("sms_time", 4000L);
        Txn samePattern = new Txn().with("pan", "1234567890").with("amount", "8.00").with("deleted", "false")
                .with("pattern_UID", "110002").time("sms_time", 5000L);
        ChainOutcome out = ChainingExecutor.apply(child, null, List.of(older, newer, otherPan, deleted, samePattern));
        assertTrue(out.chainingApplied);
        assertSame("most recent matching parent", newer, out.matchedParent);
        assertEquals(Boolean.TRUE, out.parentDeleted);
        assertNull(out.parentIncomplete);
        assertEquals("599.00", out.childFieldUpdates.get("amount"));
        assertNull(out.childDeleted);
        assertTrue(out.parentFieldUpdates.isEmpty());
    }

    @Test
    public void airtelDthNoMatchDeletesChild() {
        ParsedExpenseMessage child = parse("AIRDTH", DTH);
        Txn nope = new Txn().with("pan", "5555555555").with("amount", "1.00").with("deleted", "false")
                .with("pattern_UID", "999");
        for (List<ChainCandidate> window : List.<List<ChainCandidate>>of(Collections.emptyList(), List.of(nope))) {
            ChainOutcome out = ChainingExecutor.apply(child, null, window);
            assertTrue(out.chainingApplied);
            assertNull(out.matchedParent);
            assertEquals(Boolean.TRUE, out.childDeleted);
            assertTrue(out.childFieldUpdates.isEmpty());
        }
    }

    @Test
    public void noChainingRuleIsNotApplicable() {
        ChainOutcome out = ChainingExecutor.apply(parse("PHONPE", "paid Rs 250 to Sample Shop via PhonePe"), null, new ArrayList<ChainCandidate>());
        assertFalse(out.chainingApplied);
        assertFalse(out.matched());
    }

    // CSB 410001: amount exact, parent must be deleted (exact), date within 24h, other pattern.
    // Match copies transaction_type/pos/pan to child; parent_override deleted=true, incomplete=false.
    @Test
    public void csbDeltaAndOverrides() {
        ParsedExpenseMessage child = parse("CSBBNK", "A/c 1234-123456789-0 \nDebit 1,500.00.Cur Bal: 10,000.00");
        assertEquals("410001", child.patternUid);
        assertEquals("1,500.00", child.fields.get("amount"));
        long day = 86_400_000L;
        long childDate = 1_742_000_000_000L;
        Txn ok = new Txn().with("amount", "1500").with("deleted", "true").with("pattern_UID", "7")
                .with("transaction_type", "upi").with("pos", "Shop").with("pan", "1234")
                .time("date", childDate - day + 1000).time("sms_time", 10L);
        Txn tooOld = new Txn().with("amount", "1500").with("deleted", "true").with("pattern_UID", "7")
                .time("date", childDate - day - 1000).time("sms_time", 20L);
        Txn notDeleted = new Txn().with("amount", "1500").with("deleted", "false").with("pattern_UID", "7")
                .time("date", childDate).time("sms_time", 30L);
        Txn wrongAmount = new Txn().with("amount", "1500.01").with("deleted", "true").with("pattern_UID", "7")
                .time("date", childDate).time("sms_time", 40L);

        ChainOutcome miss = ChainingExecutor.apply(child, childDate, List.of(tooOld, notDeleted, wrongAmount));
        assertNull(miss.matchedParent);
        assertNull("no parent_nomatch in this rule", miss.childDeleted);

        ChainOutcome hit = ChainingExecutor.apply(child, childDate, List.of(tooOld, ok, notDeleted, wrongAmount));
        assertSame(ok, hit.matchedParent);
        assertEquals(Boolean.TRUE, hit.parentDeleted);
        assertEquals(Boolean.FALSE, hit.parentIncomplete);
        assertEquals("upi", hit.childFieldUpdates.get("transaction_type"));
        assertEquals("Shop", hit.childFieldUpdates.get("pos"));
        assertEquals("1234", hit.childFieldUpdates.get("pan"));

        // delta needs a child date
        assertNull(ChainingExecutor.apply(child, null, List.of(ok)).matchedParent);
    }
}
