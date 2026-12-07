plugins {
    `java-library`
}

// Plain JVM module: no Android plugin, no android.* imports, so it builds and tests without an SDK.
java {
    sourceCompatibility = JavaVersion.VERSION_17
    targetCompatibility = JavaVersion.VERSION_17
}

tasks.withType<JavaCompile>().configureEach {
    options.release.set(17)
    options.encoding = "UTF-8"
}

dependencies {
    api(libs.gson)
    testImplementation(libs.junit)
}

tasks.test {
    // In txnTracker the contract lives at <repo>/protocol; here a copy sits next to the module.
    systemProperty("protocol.dir", projectDir.resolve("protocol").absolutePath)
}
