package com.expenseengine.sms;

import java.io.IOException;

/**
 * Persistence seam for the active rule document. Replaces the Android
 * Context / SharedPreferences / openFileOutput usage of the verbatim copy.
 * Implementations must be safe to call from the thread that parses.
 */
public interface RuleStore {
    /** The active rules JSON, or null when nothing has been installed yet. */
    String readActiveRules() throws IOException;

    void writeActiveRules(String json) throws IOException;

    /** The installed rule version, or -1 when none is installed. */
    int getInstalledVersion();

    void setInstalledVersion(int version);
}
