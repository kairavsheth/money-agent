package com.expenseengine.sms;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import com.expenseengine.sms.host.Direction;
import com.expenseengine.sms.host.DirectionResult;
import com.expenseengine.sms.host.DirectionSource;
import com.expenseengine.sms.host.DirectionTable;
import com.google.gson.JsonArray;
import com.google.gson.JsonElement;
import com.google.gson.JsonObject;
import com.google.gson.JsonParser;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import org.junit.Test;

/** Runs the protocol contract's {@code cases} through DirectionTable. */
public class DirectionContractTest {
    private static Path contract() {
        String dir = System.getProperty("protocol.dir", "../protocol");
        return Paths.get(dir, "direction_table.json");
    }

    @Test
    public void bundledCopyIsByteIdenticalToProtocol() throws Exception {
        byte[] expected = Files.readAllBytes(contract());
        try (InputStream in = DirectionTable.class.getResourceAsStream("/direction_table.json")) {
            assertArrayEquals("smsengine resource drifted from protocol/direction_table.json",
                    expected, in.readAllBytes());
        }
    }

    @Test
    public void everyContractCase() throws Exception {
        String json = new String(Files.readAllBytes(contract()), StandardCharsets.UTF_8);
        JsonArray cases = JsonParser.parseString(json).getAsJsonObject().getAsJsonArray("cases");
        assertTrue(cases.size() > 0);
        int i = 0;
        for (JsonElement el : cases) {
            JsonObject c = el.getAsJsonObject();
            String type = str(c, "transactionType");
            Boolean income = c.has("income") && !c.get("income").isJsonNull() ? c.get("income").getAsBoolean() : null;
            String body = str(c, "body");
            DirectionResult r = DirectionTable.of(type, income, body);
            String label = "case #" + i++ + " " + c;
            assertEquals(label, parseDir(c.get("expected").getAsString()), r.direction);
            assertEquals(label, DirectionSource.valueOf(c.get("directionSource").getAsString().toUpperCase()), r.source);
        }
    }

    private static String str(JsonObject c, String k) {
        return c.has(k) && !c.get(k).isJsonNull() ? c.get(k).getAsString() : null;
    }

    private static Direction parseDir(String s) {
        switch (s) {
            case "cr": return Direction.CR;
            case "dr": return Direction.DR;
            default: return Direction.NOT_TRANSACTION;
        }
    }
}
