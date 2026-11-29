package com.fife.sa05

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ConnectivityDiagnosisTest {
    private fun results(vararg successful: String): List<DiagnosticResult> =
        ConnectivityDiagnostics.targets.map {
            DiagnosticResult(
                target = it,
                status = if (it.id in successful) {
                    DiagnosticStatus.SUCCESS
                } else {
                    DiagnosticStatus.FAILED
                },
                delayMs = if (it.id in successful) 100 else null
            )
        }

    @Test
    fun controlAndTwoDpiSitesConfirmBypass() {
        assertTrue(
            ConnectivityDiagnostics.bypassWorks(
                results("google", "discord", "bbc")
            )
        )
    }

    @Test
    fun dpiSitesWithoutControlDoNotConfirmBypass() {
        assertFalse(
            ConnectivityDiagnostics.bypassWorks(
                results("discord", "bbc", "signal")
            )
        )
    }

    @Test
    fun singleFailedDpiSiteStillConfirmsBypassWithTwoOfThree() {
        assertEquals(
            2,
            ConnectivityDiagnostics.bypassScore(
                results("google", "discord", "signal", "telegram")
            )
        )
        assertTrue(
            ConnectivityDiagnostics.bypassWorks(
                results("google", "discord", "signal", "telegram")
            )
        )
    }

    @Test
    fun youtubeDoesNotAffectGeneralDpiScore() {
        assertEquals(
            1,
            ConnectivityDiagnostics.bypassScore(
                results("google", "youtube", "discord")
            )
        )
    }

    @Test
    fun rule34IsNotChecked() {
        assertFalse(ConnectivityDiagnostics.targets.any { it.id == "rule34" })
        assertFalse(ConnectivityDiagnostics.autoTargets.any { it.id == "rule34" })
    }

    @Test
    fun youtubeAutoChecksWebMobileImagesAndVideoEndpoints() {
        assertEquals(
            setOf(
                "youtube-player",
                "youtube-web",
                "youtube-mobile",
                "youtube-images",
                "youtube-video"
            ),
            ConnectivityDiagnostics.youtubeAutoTargets.mapTo(linkedSetOf()) { it.id }
        )
        assertTrue(
            ConnectivityDiagnostics.youtubeAutoTargets.drop(1).all {
                it.expectedStatus == 204 && it.minimumBodyBytes == 0
            }
        )
        val player = ConnectivityDiagnostics.youtubeAutoTargets.first()
        assertEquals("POST", player.method)
        assertEquals(200, player.expectedStatus)
        assertTrue(player.requestBody.contains("ANDROID"))
        assertTrue(player.minimumBodyBytes >= 4_096)
    }

    @Test
    fun forbiddenResponseIsFailure() {
        val result = ConnectivityDiagnostics().classifyResponse(
            target = ConnectivityDiagnostics.target("discord"),
            statusCode = 403,
            bodyBytes = 1_000,
            delayMs = 100
        )

        assertEquals(DiagnosticStatus.FAILED, result.status)
    }

    @Test
    fun shortHtmlResponseIsFailure() {
        val result = ConnectivityDiagnostics().classifyResponse(
            target = ConnectivityDiagnostics.target("discord"),
            statusCode = 200,
            bodyBytes = 20,
            delayMs = 100
        )

        assertEquals(DiagnosticStatus.FAILED, result.status)
    }
}
