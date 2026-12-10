package com.chaisz.paircast

import com.chaisz.paircast.core.gateway.AccountAdminGateway
import com.chaisz.paircast.core.gateway.AuthGateway
import com.chaisz.paircast.core.gateway.ChatGateway
import com.chaisz.paircast.core.gateway.ConfigGateway
import com.chaisz.paircast.core.gateway.MetadataGateway
import com.chaisz.paircast.core.gateway.MovieCatalogGateway
import com.chaisz.paircast.core.gateway.PlaybackSyncGateway
import com.chaisz.paircast.core.gateway.RoomGateway
import com.chaisz.paircast.core.gateway.SharedSubtitleStorageGateway
import com.chaisz.paircast.core.gateway.StickerCatalogGateway
import com.chaisz.paircast.core.gateway.SubtitleGateway
import com.chaisz.paircast.core.session.PlayerPort
import com.chaisz.paircast.core.session.WatchDependencies
import com.chaisz.paircast.core.session.WatchSession
import com.chaisz.paircast.core.store.ChatSafetyStore
import com.chaisz.paircast.core.gateway.ModerationGateway
import com.chaisz.paircast.core.usecase.LoadReportsUseCase
import com.chaisz.paircast.core.usecase.LoadUsersUseCase
import com.chaisz.paircast.core.usecase.SetUserDisabledUseCase
import com.chaisz.paircast.core.usecase.DeleteUserUseCase
import com.chaisz.paircast.core.usecase.ResolveReportUseCase
import com.chaisz.paircast.data.goim.GoImModerationGateway
import com.chaisz.paircast.core.store.KeyValueStore
import com.chaisz.paircast.core.store.SecureStore
import com.chaisz.paircast.core.store.SubtitleOffsetStore
import com.chaisz.paircast.core.usecase.ChangePasswordUseCase
import com.chaisz.paircast.core.usecase.CreateUserUseCase
import com.chaisz.paircast.core.usecase.DeleteAccountUseCase
import com.chaisz.paircast.core.usecase.ListMoviesUseCase
import com.chaisz.paircast.core.usecase.LoginUseCase
import com.chaisz.paircast.core.usecase.SaveCloudConfigUseCase
import com.chaisz.paircast.core.usecase.UpdateProfileUseCase
import com.chaisz.paircast.data.files.FileStore
import com.chaisz.paircast.data.goim.GoImAccountAdminGateway
import com.chaisz.paircast.data.goim.GoImApi
import com.chaisz.paircast.data.goim.GoImAuthGateway
import com.chaisz.paircast.data.goim.GoImChatGateway
import com.chaisz.paircast.data.goim.GoImLiteLink
import com.chaisz.paircast.data.goim.GoImPlaybackSyncGateway
import com.chaisz.paircast.data.goim.GoImStickerCatalog
import com.chaisz.paircast.data.media.ServerCatalogGateway
import com.chaisz.paircast.data.media.ServerMediaApi
import com.chaisz.paircast.data.media.ServerRoomGateway
import com.chaisz.paircast.data.media.ServerSubtitleGateway
import com.chaisz.paircast.data.net.createHttpClient
import com.chaisz.paircast.data.net.platformName
import com.chaisz.paircast.data.secure.SecureConfigStore
import com.chaisz.paircast.data.secure.SessionStore
import com.goim.kmp.common.PlatformContext
import com.goim.kmp.common.clientPackageName
import com.goim.sdk.core.GoImSdkPreview
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlin.uuid.Uuid

/**
 * App-wide dependency graph shared by iOS (SwiftUI) and Android (Compose). Platforms supply
 * secret storage, plain preferences, writable directories, and a [PlatformContext] for sdk-core.
 */
@OptIn(GoImSdkPreview::class)
class PaircastGraph(
    secureStore: SecureStore,
    keyValueStore: KeyValueStore,
    cacheDirectory: String,
    supportDirectory: String,
    preferredLanguage: String,
    appVersion: String,
    platformContext: PlatformContext,
) {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private val http = createHttpClient()
    private val cache = FileStore(cacheDirectory)
    private val support = FileStore(supportDirectory)
    private val sessions = SessionStore(secureStore)
    private val api = GoImApi(
        client = http,
        clientPlatform = platformName,
        clientPackage = clientPackageName(platformContext),
    )
    private val link = GoImLiteLink(
        context = platformContext,
        scope = scope,
        deviceId = sessions.deviceId { Uuid.random().toString() },
        platform = platformName,
        api = api,
    )
    private val goImAuth: GoImAuthGateway = GoImAuthGateway(SecureConfigStore(secureStore), sessions, api, link)
    private val media = ServerMediaApi(http, api, goImAuth)
    private val catalog = ServerCatalogGateway(media)
    private val subtitles = ServerSubtitleGateway(media, cache)

    val configGateway: ConfigGateway = SecureConfigStore(secureStore)
    val authGateway: AuthGateway = goImAuth
    val roomGateway: RoomGateway = ServerRoomGateway(media, link)
    val chatGateway: ChatGateway = GoImChatGateway(link, goImAuth)
    val syncGateway: PlaybackSyncGateway = GoImPlaybackSyncGateway(link)
    val catalogGateway: MovieCatalogGateway = catalog
    val metadataGateway: MetadataGateway = catalog
    val subtitleGateway: SubtitleGateway = subtitles
    val sharedSubtitleStorage: SharedSubtitleStorageGateway = subtitles
    val stickerCatalog: StickerCatalogGateway = GoImStickerCatalog(goImAuth, http, support)
    val subtitleOffsets = SubtitleOffsetStore(keyValueStore)
    val chatSafety = ChatSafetyStore(keyValueStore)
    val moderationGateway: ModerationGateway = GoImModerationGateway(goImAuth, api)
    val accountAdminGateway: AccountAdminGateway = GoImAccountAdminGateway(goImAuth, api)

    val login get() = LoginUseCase(configGateway, authGateway)
    val deleteAccount get() = DeleteAccountUseCase(authGateway)
    val changePassword get() = ChangePasswordUseCase(authGateway)
    val updateProfile get() = UpdateProfileUseCase(authGateway)
    val saveConfig get() = SaveCloudConfigUseCase(configGateway)
    val listMovies get() = ListMoviesUseCase(configGateway, catalogGateway, metadataGateway)
    val loadReports get() = LoadReportsUseCase(authGateway, moderationGateway)
    val resolveReport get() = ResolveReportUseCase(authGateway, moderationGateway)
    val createUser get() = CreateUserUseCase(authGateway, accountAdminGateway)
    val loadUsers get() = LoadUsersUseCase(authGateway, accountAdminGateway)
    val setUserDisabled get() = SetUserDisabledUseCase(authGateway, accountAdminGateway)
    val deleteUser get() = DeleteUserUseCase(authGateway, accountAdminGateway)

    val watchDependencies: WatchDependencies
        get() = WatchDependencies(
            authGateway = authGateway,
            configGateway = configGateway,
            roomGateway = roomGateway,
            chatGateway = chatGateway,
            syncGateway = syncGateway,
            catalogGateway = catalogGateway,
            metadataGateway = metadataGateway,
            subtitleGateway = subtitleGateway,
            sharedSubtitleStorage = sharedSubtitleStorage,
            subtitleOffsets = subtitleOffsets,
            chatSafety = chatSafety,
            moderation = moderationGateway,
        )

    /** Starts a watch screen session; call [WatchSession.start] / [WatchSession.close] from the UI. */
    fun watchSession(player: PlayerPort, roomId: String?, movieId: String?, hostUserId: String?): WatchSession =
        WatchSession(watchDependencies, player, roomId, movieId, hostUserId)

    /** Call when the app returns to the foreground: re-verifies the GO-IM link right away. */
    fun onAppForeground() = link.onForeground()

    /** Drops in-memory scrape results (e.g. after switching servers). */
    suspend fun clearMetadataCache() = catalog.clearCache()

    /** Removes downloaded subtitles and cached sticker images. */
    fun clearLocalCaches() {
        runCatching { cache.deleteAll() }
        runCatching { support.deleteAll() }
    }

    fun close() {
        scope.cancel()
        http.close()
    }
}
