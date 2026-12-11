package money.agent.app.di

import android.content.Context
import androidx.room.Room
import dagger.Module
import dagger.Provides
import dagger.hilt.InstallIn
import dagger.hilt.android.qualifiers.ApplicationContext
import dagger.hilt.components.SingletonComponent
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import money.agent.app.data.AppDb
import money.agent.app.data.Settings
import money.agent.app.security.DbPassphrase
import money.agent.core.CapturePolicy
import money.agent.core.sms.RuleEngine
import money.agent.core.templates.ServedTemplateSet
import money.agent.core.templates.TemplateRegistry
import net.zetetic.database.sqlcipher.SupportOpenHelperFactory
import javax.inject.Qualifier
import javax.inject.Singleton

@Qualifier
@Retention(AnnotationRetention.BINARY)
annotation class AppScope

@Module
@InstallIn(SingletonComponent::class)
object AppModule {
    @Provides @Singleton
    fun db(@ApplicationContext context: Context): AppDb {
        System.loadLibrary("sqlcipher")
        return Room.databaseBuilder(context, AppDb::class.java, "capture.db")
            .openHelperFactory(SupportOpenHelperFactory(DbPassphrase.get(context)))
            .addMigrations(AppDb.MIGRATION_1_2, AppDb.MIGRATION_2_3, AppDb.MIGRATION_3_4, AppDb.MIGRATION_4_5, AppDb.MIGRATION_5_6)
            .build()
    }

    @Provides fun captures(db: AppDb) = db.captures()

    @Provides fun answers(db: AppDb) = db.answers()

    @Provides fun cardEvents(db: AppDb) = db.cardEvents()
    @Provides fun screenCache(db: AppDb) = db.screenCache()

    @Provides @Singleton
    fun registry(): TemplateRegistry = TemplateRegistry.DEFAULT

    @Provides @Singleton
    fun capturePolicy(registry: TemplateRegistry, settings: Settings) = CapturePolicy(registry, lazy { RuleEngine.bundled() }).apply {
        settings.servedTemplates?.let { served = ServedTemplateSet(it.templates) }
    }

    /** Outlives receivers and services, so a capture finishes even after its caller returns. */
    @Provides @Singleton @AppScope
    fun appScope(): CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
}
