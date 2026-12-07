// The app module needs the Android SDK, which only CI and developer machines have. Without it
// (`sdk.dir` in local.properties or ANDROID_HOME) only :core is built, so the pure logic and its
// tests still run anywhere with a JDK. :smsengine (plain Java) is the SMS rule engine from
// kairavsheth/txnTracker; :core wraps it.
pluginManagement {
    repositories {
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}

dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        google()
        mavenCentral()
    }
}

rootProject.name = "money-agent-android"

include(":smsengine")
include(":core")

val localProps = java.util.Properties().apply {
    val f = file("local.properties")
    if (f.exists()) f.inputStream().use { load(it) }
}
val hasSdk = localProps.getProperty("sdk.dir") != null ||
    System.getenv("ANDROID_HOME") != null || System.getenv("ANDROID_SDK_ROOT") != null
if (hasSdk) include(":app")
