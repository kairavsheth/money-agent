package com.expenseengine.sms;

/** Non-persistent {@link RuleStore}, for tests and hosts that re-install on every start. */
public final class InMemoryRuleStore implements RuleStore {
    private String json;
    private int version = -1;

    @Override
    public synchronized String readActiveRules() {
        return json;
    }

    @Override
    public synchronized void writeActiveRules(String json) {
        this.json = json;
    }

    @Override
    public synchronized int getInstalledVersion() {
        return version;
    }

    @Override
    public synchronized void setInstalledVersion(int version) {
        this.version = version;
    }
}
