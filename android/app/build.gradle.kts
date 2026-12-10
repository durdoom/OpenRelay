// OpenRelay Android app (ADR-006). The Go core arrives as a
// gomobile-generated AAR (built by CI or `gomobile bind`); it is never
// committed.
plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "io.openrelay.android"
    compileSdk = 35

    defaultConfig {
        applicationId = "io.openrelay.android"
        minSdk = 26
        targetSdk = 35
        versionCode = 1
        versionName = "0.7.0-m7"
    }

    buildTypes {
        release {
            // Shrinking is off until the gomobile AAR ships keep rules;
            // release APKs are unsigned here (CI build verifier).
            isMinifyEnabled = false
            proguardFiles(getDefaultProguardFile("proguard-android-optimize.txt"), "proguard-rules.pro")
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions {
        jvmTarget = "17"
    }
}

dependencies {
    // The gomobile-bound Go core (openrelay/mobile). Produced by:
    //   gomobile bind -target=android/arm64 -androidapi 26 -javapkg=io.openrelay \
    //     -o app/libs/openrelay-mobile.aar openrelay/mobile
    implementation(files("libs/openrelay-mobile.aar"))

    implementation("androidx.core:core-ktx:1.13.1")
    implementation("androidx.appcompat:appcompat:1.7.0")
    implementation("com.google.android.material:material:1.12.0")

    testImplementation("junit:junit:4.13.2")
}

