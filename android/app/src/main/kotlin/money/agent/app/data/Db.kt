package money.agent.app.data

import androidx.room.ColumnInfo
import androidx.room.Dao
import androidx.room.Database
import androidx.room.Entity
import androidx.room.Index
import androidx.room.Insert
import androidx.room.OnConflictStrategy
import androidx.room.PrimaryKey
import androidx.room.Query
import androidx.room.RoomDatabase
import androidx.room.migration.Migration
import androidx.sqlite.db.SupportSQLiteDatabase
import kotlinx.coroutines.flow.Flow

/**
 * One captured alert. [rawText] stays on this phone (the database is SQLCipher-encrypted); only
 * [textRedacted] and [parsedJson] are sent. Rows are never deleted by the app.
 */
@Entity(tableName = "capture", indices = [Index(value = ["clientId"], unique = true), Index("state"), Index("receivedAtMillis")])
data class CaptureRow(
    @PrimaryKey(autoGenerate = true) val id: Long = 0,
    val clientId: String,
    val source: String,
    val sender: String,
    val rawText: String,
    val textRedacted: String,
    val receivedAt: String,
    val receivedAtMillis: Long,
    val parsedJson: String?,
    /** clientId of an earlier capture of the same payment on this phone. */
    val duplicateOf: String? = null,
    val state: String = STATE_PENDING,
    val attempts: Int = 0,
    val lastError: String? = null,
    val resultStatus: String? = null,
    val proposalId: Long? = null,
    val nudgeId: Long? = null,
    val suggested: String? = null,
    val nudgeShown: Boolean = false,
    val answered: Boolean = false,
    /** P3: details | auto_posted | who_made, from the backend's result. */
    val nudgeKind: String? = null,
    /** P4: the trip the member had switched on when this arrived. */
    val contextId: Long? = null,
    /** Read back from the SMS inbox by a backfill: sent like any capture, never nudged. */
    @ColumnInfo(defaultValue = "0") val backfill: Boolean = false,
) {
    companion object {
        const val STATE_PENDING = "pending"
        const val STATE_SENT = "sent"
        /** The backend refused this event on its own (400). Kept and shown; not retried. */
        const val STATE_REFUSED = "refused"
    }
}

/** A member's answer to a nudge, queued until it reaches POST /answers. */
@Entity(tableName = "answer", indices = [Index("state")])
data class AnswerRow(
    @PrimaryKey(autoGenerate = true) val id: Long = 0,
    /** Known when the nudge came from the backend's result. */
    val proposalId: Long?,
    /** Set instead when the member answered a nudge shown before the event reached the backend. */
    val captureClientId: String?,
    val action: String,
    val category: String? = null,
    val note: String? = null,
    val createdAtMillis: Long,
    val state: String = STATE_PENDING,
    val lastError: String? = null,
    /** P3: member | family | shared; null keeps the backend's default (the spender). */
    val spentFor: String? = null,
    val spentForMemberId: Long? = null,
    /** P3: the answer to "who made this?" (action "who"). */
    val spentByMemberId: Long? = null,
) {
    companion object {
        const val STATE_PENDING = "pending"
        const val STATE_SENT = "sent"
        /** Nothing to answer: the event was unparsed, refused, or already answered (409). */
        const val STATE_DROPPED = "dropped"
    }
}

@Dao
interface CaptureDao {
    @Insert(onConflict = OnConflictStrategy.IGNORE)
    suspend fun insert(row: CaptureRow): Long

    @Query("SELECT * FROM capture WHERE id = :id")
    suspend fun byId(id: Long): CaptureRow?

    @Query("SELECT * FROM capture WHERE clientId = :clientId")
    suspend fun byClientId(clientId: String): CaptureRow?

    @Query("SELECT * FROM capture WHERE state = 'pending' ORDER BY id LIMIT :limit")
    suspend fun pending(limit: Int): List<CaptureRow>

    @Query("SELECT * FROM capture WHERE parsedJson IS NOT NULL AND receivedAtMillis >= :sinceMillis AND id != :excludeId")
    suspend fun parsedSince(sinceMillis: Long, excludeId: Long): List<CaptureRow>

    @Query("UPDATE capture SET duplicateOf = :dupOf WHERE id = :id")
    suspend fun markDuplicate(id: Long, dupOf: String)

    @Query(
        "UPDATE capture SET state = 'sent', resultStatus = :status, proposalId = :proposalId, nudgeId = :nudgeId, " +
            "suggested = :suggested, lastError = :message, nudgeKind = :nudgeKind WHERE clientId = :clientId",
    )
    suspend fun markSent(clientId: String, status: String, proposalId: Long?, nudgeId: Long?, suggested: String?, message: String?, nudgeKind: String?)

    @Query("UPDATE capture SET state = 'refused', lastError = :error WHERE id = :id")
    suspend fun markRefused(id: Long, error: String)

    @Query("UPDATE capture SET attempts = attempts + 1, lastError = :error WHERE id IN (:ids)")
    suspend fun markAttempt(ids: List<Long>, error: String)

    /** SMS the backend got without a parse (newest first), for a second reading on the phone. */
    @Query("SELECT * FROM capture WHERE source = 'sms' AND parsedJson IS NULL AND resultStatus = 'unparsed' ORDER BY id DESC LIMIT :limit")
    suspend fun unparsedSms(limit: Int): List<CaptureRow>

    /** A second reading: queued to be sent again (the backend proposes it from the same event). */
    @Query("UPDATE capture SET parsedJson = :parsedJson, state = 'pending', attempts = 0, lastError = NULL, resultStatus = NULL, nudgeShown = 1 WHERE id = :id")
    suspend fun reparsed(id: Long, parsedJson: String)

    /** Checked once: still nothing to read in it. */
    @Query("UPDATE capture SET resultStatus = 'unparsed_checked' WHERE id = :id")
    suspend fun stillUnparsed(id: Long)

    @Query("UPDATE capture SET nudgeShown = 1 WHERE id = :id")
    suspend fun markNudged(id: Long)

    @Query("UPDATE capture SET answered = 1 WHERE id = :id")
    suspend fun markAnswered(id: Long)

    @Query("SELECT * FROM capture ORDER BY id DESC LIMIT :limit")
    fun recent(limit: Int): Flow<List<CaptureRow>>

    @Query("SELECT COUNT(*) FROM capture WHERE state = 'pending'")
    fun pendingCount(): Flow<Int>

    /** Captures of a message (same source, sender and text: the client id's hash) near a time. */
    @Query("SELECT COUNT(*) FROM capture WHERE clientId LIKE :prefix || '-%-' || :hash AND receivedAtMillis BETWEEN :from AND :to")
    suspend fun countNear(prefix: String, hash: String, from: Long, to: Long): Int

    /** Bank messages read back from the inbox since a time (this run's, and earlier runs' of the same days). */
    @Query("SELECT COUNT(*) FROM capture WHERE backfill = 1 AND receivedAtMillis >= :fromMillis")
    suspend fun countBackfill(fromMillis: Long): Int

    @Query("SELECT COUNT(*) FROM capture WHERE backfill = 1 AND state = 'pending'")
    suspend fun pendingBackfill(): Int
}

@Dao
interface AnswerDao {
    @Insert
    suspend fun insert(row: AnswerRow): Long

    @Query("SELECT * FROM answer WHERE state = 'pending' ORDER BY id")
    suspend fun pending(): List<AnswerRow>

    @Query("UPDATE answer SET proposalId = :proposalId WHERE id = :id")
    suspend fun setProposal(id: Long, proposalId: Long)

    @Query("UPDATE answer SET state = :state, lastError = :error WHERE id = :id")
    suspend fun setState(id: Long, state: String, error: String?)

    @Query("SELECT COUNT(*) FROM answer WHERE state = 'pending'")
    fun pendingCount(): Flow<Int>

    /** Answers already given to this proposal: "who made it?" ones, or the rest. */
    @Query(
        "SELECT COUNT(*) FROM answer WHERE proposalId = :proposalId AND state != 'dropped' " +
            "AND ((:who AND action = 'who') OR (NOT :who AND action != 'who'))",
    )
    suspend fun countForProposal(proposalId: Long, who: Boolean): Int

    @Query("SELECT lastError FROM answer WHERE state = 'pending' AND lastError IS NOT NULL ORDER BY id DESC LIMIT 1")
    fun lastError(): Flow<String?>
}

/**
 * What the member did with a card (shown, tap, chip, dismiss, snooze, hide, not_useful, reply),
 * queued until it reaches POST /cards/events. It is the data a later ranker learns from.
 */
@Entity(tableName = "card_event")
data class CardEventRow(
    @PrimaryKey(autoGenerate = true) val id: Long = 0,
    val clientId: String,
    val cardId: String,
    val cardKind: String,
    val event: String,
    val detail: String? = null,
    val untilMillis: Long? = null,
    val msToAct: Long? = null,
    val atMillis: Long,
)

@Dao
interface CardEventDao {
    @Insert
    suspend fun insert(row: CardEventRow): Long

    @Query("SELECT * FROM card_event ORDER BY id LIMIT :limit")
    suspend fun pending(limit: Int): List<CardEventRow>

    @Query("DELETE FROM card_event WHERE id IN (:ids)")
    suspend fun delete(ids: List<Long>)
}

/**
 * The last Home and History the server sent, as JSON, so the app opens with them (and an "as of"
 * time) before the network answers, or without one. Encrypted with the rest of the database.
 */
@Entity(tableName = "screen_cache")
data class ScreenCacheRow(
    @PrimaryKey val key: String,
    val json: String,
    val atMillis: Long,
)

@Dao
interface ScreenCacheDao {
    @Insert(onConflict = androidx.room.OnConflictStrategy.REPLACE)
    suspend fun put(row: ScreenCacheRow)

    @Query("SELECT * FROM screen_cache WHERE `key` = :key")
    suspend fun get(key: String): ScreenCacheRow?
}

@Database(entities = [CaptureRow::class, AnswerRow::class, CardEventRow::class, ScreenCacheRow::class], version = 6, exportSchema = true)
abstract class AppDb : RoomDatabase() {
    abstract fun captures(): CaptureDao
    abstract fun answers(): AnswerDao
    abstract fun cardEvents(): CardEventDao
    abstract fun screenCache(): ScreenCacheDao

    companion object {
        /** P3: nudge kinds and attribution answers. */
        val MIGRATION_1_2 = object : Migration(1, 2) {
            override fun migrate(db: SupportSQLiteDatabase) {
                db.execSQL("ALTER TABLE capture ADD COLUMN nudgeKind TEXT")
                db.execSQL("ALTER TABLE answer ADD COLUMN spentFor TEXT")
                db.execSQL("ALTER TABLE answer ADD COLUMN spentForMemberId INTEGER")
                db.execSQL("ALTER TABLE answer ADD COLUMN spentByMemberId INTEGER")
            }
        }

        /** P4: the active trip on each capture. */
        val MIGRATION_2_3 = object : Migration(2, 3) {
            override fun migrate(db: SupportSQLiteDatabase) {
                db.execSQL("ALTER TABLE capture ADD COLUMN contextId INTEGER")
            }
        }

        /** Card events queued for POST /cards/events (app 0.20.0). */
        val MIGRATION_5_6 = object : Migration(5, 6) {
            override fun migrate(db: SupportSQLiteDatabase) {
                db.execSQL("CREATE TABLE IF NOT EXISTS `screen_cache` (`key` TEXT NOT NULL, `json` TEXT NOT NULL, `atMillis` INTEGER NOT NULL, PRIMARY KEY(`key`))")
            }
        }

        val MIGRATION_4_5 = object : Migration(4, 5) {
            override fun migrate(db: SupportSQLiteDatabase) {
                db.execSQL(
                    "CREATE TABLE IF NOT EXISTS `card_event` (`id` INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL, `clientId` TEXT NOT NULL, " +
                        "`cardId` TEXT NOT NULL, `cardKind` TEXT NOT NULL, `event` TEXT NOT NULL, `detail` TEXT, `untilMillis` INTEGER, " +
                        "`msToAct` INTEGER, `atMillis` INTEGER NOT NULL)",
                )
            }
        }

        /** Backfill: SMS read back from the inbox are marked so they are never nudged. */
        val MIGRATION_3_4 = object : Migration(3, 4) {
            override fun migrate(db: SupportSQLiteDatabase) {
                db.execSQL("ALTER TABLE capture ADD COLUMN backfill INTEGER NOT NULL DEFAULT 0")
            }
        }
    }
}
