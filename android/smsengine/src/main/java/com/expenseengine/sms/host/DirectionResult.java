package com.expenseengine.sms.host;

import java.util.Objects;

/** A direction plus how it was decided. */
public final class DirectionResult {
    public final Direction direction;
    public final DirectionSource source;

    public DirectionResult(Direction direction, DirectionSource source) {
        this.direction = direction;
        this.source = source;
    }

    @Override public boolean equals(Object o) {
        return o instanceof DirectionResult
                && ((DirectionResult) o).direction == direction && ((DirectionResult) o).source == source;
    }

    @Override public int hashCode() { return Objects.hash(direction, source); }

    @Override public String toString() { return direction + "/" + source; }
}
