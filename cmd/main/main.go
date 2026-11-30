package main

import (
	"beanpon_messenger/cache"
	"beanpon_messenger/config"
	"beanpon_messenger/database"
	"beanpon_messenger/gamealert"
	"beanpon_messenger/gamechat"
	"beanpon_messenger/handlers"
	"beanpon_messenger/middleware"
	"beanpon_messenger/models"
	"beanpon_messenger/services"
	"beanpon_messenger/utils"
	"beanpon_messenger/watch"
	"beanpon_messenger/websocket"
	"beanpon_messenger/xmpp"
	"context"
	"crypto/subtle"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Depado/ginprom"
	"github.com/gin-gonic/gin"
)

func main() {
	// 🕒 Global timezone UTC olarak set et
	time.Local = time.UTC
	log.Printf("✅ Global timezone UTC olarak ayarlandı")

	// Konfigürasyonu yükle
	cfg := config.LoadConfig()

	// Media full URL prefiksi (Laravel APP_URL) — filePathS3 üçün.
	utils.SetBaseURL(cfg.AppURL)

	// GORM ile PostgreSQL'e bağlan
	database.InitializePostgreSQL(cfg)

	// Bandwidth tracking — async writer (request axınını bloklamır).
	go middleware.StartBandwidthWriter(database.GetDB())

	// 🚀 Redis cache layer — Laravel ilə paylaşılan spam_ban statusu üçün.
	// REDIS_ENABLED=false olsa belə tətbiq işləyir (cache çağırışları no-op
	// olur, DB-yə düşür). Boot dayanmır.
	cache.Initialize(cfg.Cache)

	// Soft-throttle: bad_traffic flag-lı user-lərə gecikmə (env saniyə).
	handlers.InitBadTraffic(cfg.BadTrafficDelaySeconds, cfg.BadTrafficCacheSeconds)

	// ✅ Conversations cədvəlinə reaksiya sütunlarını əlavə et (idempotent)
	if err := database.DB.Exec(`
		ALTER TABLE conversations
		ADD COLUMN IF NOT EXISTS last_reaction_emoji VARCHAR(16),
		ADD COLUMN IF NOT EXISTS last_reaction_at TIMESTAMPTZ,
		ADD COLUMN IF NOT EXISTS last_reaction_by_user_id BIGINT
	`).Error; err != nil {
		log.Printf("⚠️ conversations reaction sütunları əlavə edilə bilmədi: %v", err)
	} else {
		log.Printf("✅ conversations reaction sütunları hazırdır")
	}

	// ✅ Conversations cədvəlinə arxiv sütunlarını əlavə et (idempotent, per-user)
	if err := database.DB.Exec(`
		ALTER TABLE conversations
		ADD COLUMN IF NOT EXISTS user1_archived BOOLEAN NOT NULL DEFAULT FALSE,
		ADD COLUMN IF NOT EXISTS user2_archived BOOLEAN NOT NULL DEFAULT FALSE,
		ADD COLUMN IF NOT EXISTS user1_archived_at TIMESTAMPTZ,
		ADD COLUMN IF NOT EXISTS user2_archived_at TIMESTAMPTZ
	`).Error; err != nil {
		log.Printf("⚠️ conversations arxiv sütunları əlavə edilə bilmədi: %v", err)
	} else {
		log.Printf("✅ conversations arxiv sütunları hazırdır")
	}

	// ✅ Conversations cədvəlinə ZƏNG SƏSSİZ (calls DnD) sütunları (idempotent,
	// per-user). A söhbətdə zəngləri səssizə alanda B A-ya zəng edəndə A-nın
	// cihazı çalınmır. Laravel CallController::start bu bayrağı oxuyur.
	if err := database.DB.Exec(`
		ALTER TABLE conversations
		ADD COLUMN IF NOT EXISTS user1_calls_muted BOOLEAN NOT NULL DEFAULT FALSE,
		ADD COLUMN IF NOT EXISTS user2_calls_muted BOOLEAN NOT NULL DEFAULT FALSE
	`).Error; err != nil {
		log.Printf("⚠️ conversations zəng-səssiz sütunları əlavə edilə bilmədi: %v", err)
	} else {
		log.Printf("✅ conversations zəng-səssiz sütunları hazırdır")
	}

	// ✅ Conversations cədvəlinə pin (sabitləmə) sütunlarını əlavə et
	// (idempotent, per-user). Pin olunmuş söhbət istifadəçinin siyahısında ən
	// yuxarı gəlir; bir neçə söhbət pin oluna bilər, pinned_at-a görə sıralanır.
	if err := database.DB.Exec(`
		ALTER TABLE conversations
		ADD COLUMN IF NOT EXISTS user1_pinned BOOLEAN NOT NULL DEFAULT FALSE,
		ADD COLUMN IF NOT EXISTS user2_pinned BOOLEAN NOT NULL DEFAULT FALSE,
		ADD COLUMN IF NOT EXISTS user1_pinned_at TIMESTAMPTZ,
		ADD COLUMN IF NOT EXISTS user2_pinned_at TIMESTAMPTZ
	`).Error; err != nil {
		log.Printf("⚠️ conversations pin sütunları əlavə edilə bilmədi: %v", err)
	} else {
		log.Printf("✅ conversations pin sütunları hazırdır")
	}

	// ✅ Conversations cədvəlinə nickname (ləqəb) sütunları — per-user,
	// birtərəfli. user1_nickname = user1-in user2 üçün qoyduğu ad (yalnız
	// user1 görür). idempotent.
	if err := database.DB.Exec(`
		ALTER TABLE conversations
		ADD COLUMN IF NOT EXISTS user1_nickname VARCHAR(60),
		ADD COLUMN IF NOT EXISTS user2_nickname VARCHAR(60)
	`).Error; err != nil {
		log.Printf("⚠️ conversations nickname sütunları əlavə edilə bilmədi: %v", err)
	} else {
		log.Printf("✅ conversations nickname sütunları hazırdır")
	}

	// ✅ Conversations cədvəlinə per-conversation çat fonu (wallpaper) seçimi.
	// user1_wallpaper_id = user1-in BU söhbət üçün seçdiyi Laravel wallpaper ID.
	// NULL → qlobal seçim (user_settings), o da NULL → default. idempotent.
	if err := database.DB.Exec(`
		ALTER TABLE conversations
		ADD COLUMN IF NOT EXISTS user1_wallpaper_id BIGINT,
		ADD COLUMN IF NOT EXISTS user2_wallpaper_id BIGINT
	`).Error; err != nil {
		log.Printf("⚠️ conversations wallpaper sütunları əlavə edilə bilmədi: %v", err)
	} else {
		log.Printf("✅ conversations wallpaper sütunları hazırdır")
	}

	// ✅ Qrup üzv limiti: 5000 (yaradan daxil). Boot-da KÖHNƏ limitli
	// (50/150/256/500) qruplar 5000-ə qaldırılır. İdempotent (yalnız 5000-dən
	// fərqli olanlar dəyişir).
	if err := database.DB.Exec(`
		UPDATE conversations SET max_members = 5000
		WHERE chat_type = 'group' AND max_members <> 5000
	`).Error; err != nil {
		log.Printf("⚠️ qrup max_members 5000-ə qaldırıla bilmədi: %v", err)
	} else {
		log.Printf("✅ qrup max_members limiti 5000")
	}

	// ✅ Messages cədvəlinə ulduzlu mesaj (star) sütunları — per-user.
	// starred_by_sender/receiver. idempotent.
	if err := database.DB.Exec(`
		ALTER TABLE messages
		ADD COLUMN IF NOT EXISTS starred_by_sender BOOLEAN NOT NULL DEFAULT FALSE,
		ADD COLUMN IF NOT EXISTS starred_by_receiver BOOLEAN NOT NULL DEFAULT FALSE
	`).Error; err != nil {
		log.Printf("⚠️ messages star sütunları əlavə edilə bilmədi: %v", err)
	} else {
		log.Printf("✅ messages star sütunları hazırdır")
	}

	// Servisleri başlat
	encryptionService := services.NewEncryptionService(cfg.AESKey)

	// 1. MEVCUT SİSTEM: Özel Mesajlaşma (Chat) Hub'ı
	wsHub := websocket.NewHub(database.DB, encryptionService, cfg)

	// ── DEPLOY 3 / DM-S3: AÇILIŞTAKİ GLOBAL PRESENCE SIFIRLAMASI ────────────
	//
	// ÖNCE: her açılışta koşulsuz `UPDATE user_presences SET is_online = false
	// ... WHERE is_online = true`. Tek instans varken makul, ama:
	//   • ÇOK INSTANS varsa yeni açılan replica DİĞER replica'lardaki online
	//     kullanıcıları da offline yazıyor → "online görünmüyorum" şikayeti;
	//   • `total_online_seconds` hiç işlenmiyor → her deploy'da o anki bütün
	//     oturum süreleri kayboluyor (bak `setUsersOfflineBulk`).
	//
	// SONRA: düzgün kapanış (`wsHub.Shutdown`) presence'i ZATEN doğru şekilde
	// kapatıyor. Bu satır yalnızca "proses SIGKILL yedi / OOM oldu" hâli için
	// bir emniyet ağı olarak kalıyor ve KAPATILABİLİR hâle geldi.
	//
	// PRESENCE_RESET_ON_BOOT=false  → çok instanslı kurulumda bunu kullanın.
	// Varsayılan (env yoksa) bugünkü davranışın AYNISIDIR.
	if os.Getenv("PRESENCE_RESET_ON_BOOT") != "false" {
		database.DB.Exec("UPDATE user_presences SET is_online = false, last_seen_at = NOW() WHERE is_online = true")
	} else {
		log.Printf("ℹ️ PRESENCE_RESET_ON_BOOT=false — açılışta global presence sıfırlaması atlandı")
	}

	go wsHub.Run()

	// Issue 4: instance-lar arası canlı yayım + paylaşılan presence.
	// Redis söndürülübsə hər ikisi no-op-dur (davranış tək instansdakı kimi
	// qalır). Bax websocket/cluster.go.
	go wsHub.StartClusterSubscriber(context.Background())
	go wsHub.StartPresenceHeartbeat(context.Background())
	// ÖLÇÜM: bağlı istemci sayısı / kuyruk derinliği / atılan yayın frame'i —
	// 15 saniyede bir örneklenir, `/metrics` ucundan okunur.
	go wsHub.StartMetricsSampler(context.Background())

	// 1b. XMPP BRIDGE (transport migration for chat_page / group_chat_page).
	// No-op unless XMPP_ENABLED=true. The Hub implements both xmpp.LegacyDelivery
	// and xmpp.IngressSink (see websocket/hub_xmpp.go). When enabled, the Hub's
	// egress seam routes messages to NEW (XMPP) recipients while OLD recipients
	// keep the legacy WS path. See xmpp/WIRING.md and xmpp/CLAUDE.md.
	xmppCfg := xmpp.LoadConfig()
	xmppReg := xmpp.NewRegistry(2 * time.Minute)
	xmppBridge := xmpp.NewBridge(xmppCfg, xmppReg, wsHub, wsHub)
	wsHub.AttachXMPP(xmppBridge)
	// Chat streaks ("seriya"): DM activity signal → piokio_community (chat_streak.go).
	wsHub.AttachChatStreak(cfg.CommunityInternalURL, cfg.CommunityInternalAPIKey)
	xmppBridge.Start() // no-op when disabled
	if xmppCfg.Enabled {
		log.Printf("✅ XMPP bridge enabled (component=%s domain=%s)", xmppCfg.ComponentName, xmppCfg.Domain)
	} else {
		log.Printf("ℹ️  XMPP bridge disabled (XMPP_ENABLED=false) — legacy WebSocket only")
	}

	// 🔍 MODERASIYA SİSTEMİ
	// Mesajlar şifrələnmədən əvvəl arxa planda AI (OpenAI gpt-4o-mini) ilə
	// analiz edilir. Mesaj göndərmə HEÇ bloklanmır — analiz queue + worker
	// pool ilə tamamilə asinxron baş verir. Risk aşkar edilərsə nəticə
	// message_moderation_logs tablosuna yazılır; off_platform kateqoriyasında
	// mesajı YAZAN adama xəbərdarlıq notification-ı gedir.
	moderationAI := services.NewModerationAIService(cfg.OpenAIAPIKey)
	moderationQueue := services.NewModerationQueue(moderationAI, database.DB, cfg, wsHub)
	moderationQueue.Start()
	// WS axını üçün enqueue callback-ini hub-a bağla.
	wsHub.SetModerationEnqueue(func(messageID string, senderID, receiverID uint, plainText string, createdAt time.Time) {
		moderationQueue.Enqueue(services.ModerationJob{
			MessageID:  messageID,
			SenderID:   senderID,
			ReceiverID: receiverID,
			PlainText:  plainText,
			CreatedAt:  createdAt,
		})
	})

	// 2. YENİ SİSTEM: Canlı Yayın Odaları (Live) Hub'ı
	liveHub := websocket.NewLiveHub()
	go liveHub.Run()
	go liveHub.RunMafiaTimer() // Mafia oyunu mərhələ taymeri

	// 3. RAVE Hub'ı
	raveHub := websocket.NewRaveHub()
	go raveHub.Run()

	// 4. Birlikdə izlə (watch party) — REST /api/v1/watch/*, WS /ws/watch,
	// sweeper + hub ticker. Contract: docs/WATCH_PARTY.md.
	watchModule := watch.New(database.DB, watch.Config{
		CloudToken:            cfg.CloudToken,
		BackendURL:            cfg.BackendUrl,
		YouTubeAPIKey:         cfg.YouTubeAPIKey,
		YouTubeSearchDailyMax: cfg.YouTubeSearchDailyMax,
	})
	watchModule.Start(context.Background())

	// 5. Oyun masalarının söhbəti (domino / Pio / loto) — WS /ws/game-chat.
	// Canlı otaq söhbətinin imkanları (mətn, GIF, şəkil, Piound, cavab, süzgəc,
	// kölgə ban, bloklar), amma şifrəsiz və bazasız: masa keçicidir, söhbəti də
	// yaddaşda durur. Giriş biletini piokio_game verir (ortaq JWT sirri).
	// Müqavilə: docs/GAME_CHAT.md.
	gameChatHosts := append([]string{}, gamechat.DefaultMediaHosts...)
	if h := strings.TrimPrefix(strings.TrimPrefix(cfg.AppURL, "https://"), "http://"); h != "" {
		if i := strings.IndexAny(h, "/:"); i >= 0 {
			h = h[:i]
		}
		gameChatHosts = append(gameChatHosts, strings.ToLower(h))
	}
	gameChat := gamechat.New(gamechat.Deps{
		Secret:  cfg.JWTSecret,
		BadWord: utils.ContainsBadWord,
		Blocked: func(a, b uint64) bool { return models.IsBlocked(database.DB, uint(a), uint(b)) },
		Shadow: func(uid uint64) bool {
			var spam bool
			database.DB.Table("users").Select("live_spam").Where("id = ?", uid).Scan(&spam)
			return spam
		},
		FullURL: func(path string) string {
			if full := utils.PrependS3URL(&path); full != nil {
				return *full
			}
			return ""
		},
		MediaHosts: gameChatHosts,

		// Voice chat of the table (LiveKit); empty values = the feature is off.
		LiveKitURL:    cfg.LiveKitHost,
		LiveKitKey:    cfg.LiveKitAPIKey,
		LiveKitSecret: cfg.LiveKitAPISecret,
	})
	gameChat.Start(context.Background())

	// 6. "Oyunçu axtarılır" bildirişləri — REST /api/v1/game-alerts/*, piokio_game
	// siqnalı POST /internal/game-alerts/seek (öz imzası ilə). Müqavilə:
	// docs/GAME_ALERTS.md.
	gameAlerts := gamealert.New(database.DB, gamealert.Config{
		Secret:     cfg.JWTSecret,
		CloudToken: cfg.CloudToken,
		BackendURL: cfg.BackendUrl,
	})
	gameAlerts.Start(context.Background())

	// Handler'ları oluştur
	messageHandler := handlers.NewMessageHandler(encryptionService, wsHub)
	// HTTP axını üçün moderasiya queue-sunu handler-a bağla.
	messageHandler.SetModerationQueue(moderationQueue)
	// Scheduled DMs ("Mesajı planla", Premium): API + the sender loop (every 15 s).
	scheduledHandler := handlers.NewScheduledMessageHandler(messageHandler)
	scheduledHandler.Start(context.Background())
	conversationHandler := handlers.NewConversationHandler(wsHub, encryptionService)
	groupHandler := handlers.NewGroupHandler(wsHub, encryptionService)
	groupMsgHandler := handlers.NewGroupMessageHandler(encryptionService, wsHub)
	roomHandler := handlers.NewRoomHandler(wsHub, encryptionService)
	raveHandler := handlers.NewRaveHandler(raveHub) // ← YENİ

	// Voice/media upload — Laravel MessageController::uploadVoice/uploadMedia portu.
	s3Uploader := services.NewS3Uploader(cfg.S3.Bucket, cfg.S3.Region, cfg.S3.Endpoint, cfg.S3.Key, cfg.S3.Secret, cfg.S3.PathStyle)
	uploadHandler := handlers.NewUploadHandler(s3Uploader)

	// Issue 56: sahibsiz (heç bir mesaja bağlanmayan) S3 media obyektlərinin
	// izlənməsi + dövri təmizlənməsi. Cədvəl yoxdursa özünü söndürür — heç bir
	// yükləmə axını pozulmur. Bax MIGRATION_chat_media_objects.md.
	mediaTracker := services.NewMediaTracker(database.GetDB(), s3Uploader)
	services.SetMediaTracker(mediaTracker)
	go mediaTracker.StartReaper(context.Background())

	// ── GIN ARTIQ RELEASE MODUNDA ───────────────────────────────────────────
	//
	// ÖNCE: `gin.SetMode` bu repo-da HEÇ BİR YERDƏ çağırılmırdı (grep: 0
	// nəticə), yəni proses DEBUG modunda işləyirdi. İki ayrı xərci vardı:
	//   1. `gin.Default()` = `New() + Logger() + Recovery()`. `gin.Logger()`
	//      HƏR HTTP sorğusu üçün formatlanmış bir sətri SİNXRON olaraq stdout-a
	//      yazır — yəni `/api/v1/messages` POST-u (hər mesaj) cavab
	//      tamamlanmadan əvvəl bir stderr/stdout yazımı ödəyir.
	//   2. Debug modunda Gin `[GIN-debug]` route cədvəlini və xəbərdarlıq
	//      bannerini çap edir və daxili `IsDebugging()` yoxlamaları açıq qalır.
	//
	// `docker-compose.yml`-dəki `ENV=production` Gin üçün heç bir məna daşımır.
	//
	// SONRA: release modu + `gin.New()` (yalnız `Recovery`). Sorğu log-una
	// ehtiyac olduqda `GIN_ACCESS_LOG=true` ilə geri açılır. `/metrics`
	// (ginprom) onsuz da bütün sorğuları ölçür — status/latensiya oradan
	// izlənməlidir, hər sorğu üçün mətn sətrindən yox.
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery())
	if strings.EqualFold(strings.TrimSpace(os.Getenv("GIN_ACCESS_LOG")), "true") {
		router.Use(gin.Logger())
		log.Println("⚠️ GIN_ACCESS_LOG=true — hər HTTP sorğusu üçün log sətri yazılacaq")
	}

	// Issue 54: multipart parse zamanı RAM-da saxlanılacaq maksimum həcm.
	// Gin default-u 32 MB-dır; bundan böyük hissələr müvəqqəti fayla axır.
	// 8 MB → tipik şəkil/səs tamamilə RAM-da qalır, böyük videolar isə diskə
	// düşür (RAM zirvəsi paralel upload sayına vurulmur). Faylın ÖZ hard
	// limiti upload_handler.go-dakı http.MaxBytesReader ilə qoyulur.
	router.MaxMultipartMemory = 8 << 20 // 8 MB

	p := ginprom.New(
		ginprom.Engine(router),
		ginprom.Namespace("beanpon"),
		ginprom.Subsystem("messenger"),
	)
	router.Use(p.Instrument())

	// CORS middleware
	router.Use(func(c *gin.Context) {
		c.Header("Access-Control-Allow-Origin", "*")
		c.Header("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
		c.Header("Access-Control-Allow-Headers", "authorization,content-type")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}

		c.Next()
	})

	// Bandwidth tracking — WS xaric bütün route-ları ölçür, response-u
	// gözlətmir (qeydi async kanala atır).
	router.Use(middleware.BandwidthMiddleware())

	// 🔌 WEBSOCKET ENDPOINT'LERİ
	router.GET("/ws", middleware.JWTMiddlewareForWebSocket(cfg.JWTSecret), wsHub.HandleWebSocket)
	router.GET("/ws/live", middleware.JWTMiddlewareForWebSocket(cfg.JWTSecret), liveHub.HandleWebSocket)
	router.GET("/ws/rave", middleware.JWTMiddlewareForWebSocket(cfg.JWTSecret), raveHandler.HandleWebSocket) // ← YENİ
	router.GET("/ws/watch", middleware.JWTMiddlewareForWebSocket(cfg.JWTSecret), watchModule.HandleWS)
	router.GET("/ws/game-chat", middleware.JWTMiddlewareForWebSocket(cfg.JWTSecret), func(c *gin.Context) {
		uid, _ := c.Get("user_id")
		id, _ := uid.(uint)
		gameChat.ServeWS(c.Writer, c.Request, uint64(id))
	})

	// Mesajlaşma API route'ları (JWT korumalı)
	api := router.Group("/api/v1")
	api.Use(middleware.JWTMiddleware(cfg.JWTSecret))
	{
		// ── Voice/media upload (Laravel messenger/upload-*) ──────────────
		api.POST("/messenger/upload-voice", uploadHandler.UploadVoice)
		api.POST("/messenger/upload-media", uploadHandler.UploadMedia)

		// ── DM: Mesaj operasyonları ──────────────────────────────────────
		api.POST("/messages", messageHandler.SendMessage)
		api.POST("/messages/broadcast", messageHandler.BroadcastMessage)
		api.GET("/messages/:user_id", messageHandler.GetMessages)
		// In-chat DM search (WhatsApp-style) — additive, only new clients call it.
		api.GET("/messages/:user_id/search", messageHandler.SearchMessages)
		api.PUT("/messages/:message_id/read", messageHandler.MarkAsRead)
		api.PUT("/messages/:message_id", messageHandler.EditMessage)
		api.DELETE("/messages/:message_id", messageHandler.DeleteMessage)
		api.POST("/messages/:message_id/star", messageHandler.ToggleStar)
		// ① "Bir dəfə bax" media açıldı (DM) — opened_by JSON-a yazılır,
		// message_edited WS event-i ilə hər iki tərəfə yayılır.
		api.POST("/messages/:message_id/view-once-opened", messageHandler.MarkViewOnceOpened)

		// Batch mark-as-read — bir söhbətdəki bütün okunmamış mesajları
		// (qarşı tərəfdən gələnləri) eyni anda okundu işarələ. Native
		// inline reply (Quick Reply) bunu chağırır.
		api.POST("/conversations/:other_user_id/mark-read", messageHandler.MarkConversationAsRead)

		// Delta sync — reconnect zamanı buraxılmış DM dəyişikliklərini doldur
		// (yeni mesaj / edit / read-delivered / silinmə). Yalnız yeni client-lər
		// çağırır; köhnə client-lərə təsiri yoxdur (tam additiv).
		api.GET("/messages/sync", messageHandler.SyncMessages)

		// Scheduled DMs — handlers/scheduled_message_handler.go.
		api.GET("/messages/scheduled", scheduledHandler.List)
		api.POST("/messages/scheduled", scheduledHandler.Create)
		api.PUT("/messages/scheduled/:id", scheduledHandler.Update)
		api.DELETE("/messages/scheduled/:id", scheduledHandler.Delete)
		api.POST("/messages/scheduled/:id/send-now", scheduledHandler.SendNow)

		api.DELETE("/conversations/:other_user_id/clear", messageHandler.ClearConversation)
		api.DELETE("/conversations/clear-all", messageHandler.ClearAllMyMessages)

		// ── XMPP: istemci giriş token'ı ──────────────────────────────────
		// İstemci (yeni sürüm) XMPP'ye bağlanmadan önce buradan jid'li
		// kısa-ömürlü token alır. ejabberd yerleşik JWT auth'u doğrular.
		api.POST("/xmpp/token", xmppBridge.TokenHandler(cfg.JWTSecret))

		// ── DM: Sohbet operasyonları ─────────────────────────────────────
		api.GET("/conversations", messageHandler.GetConversations)
		api.GET("/unread-count", messageHandler.GetUnreadCount)
		// Share modal — recency+frequency-əsaslı tövsiyə list (wave/post share).
		api.GET("/conversations/share-recipients", messageHandler.GetShareRecipients)

		// ── DM: Conversation request yönetimi ───────────────────────────
		api.GET("/conversation-requests", conversationHandler.GetPendingRequests)
		api.GET("/conversation-requests/count", conversationHandler.GetPendingRequestCount)
		api.POST("/conversation-requests/:requester_id/accept", conversationHandler.AcceptConversationRequest)
		api.POST("/conversation-requests/:requester_id/reject", conversationHandler.RejectConversationRequest)

		// ── DM: Conversation yönetimi ────────────────────────────────────
		api.GET("/conversations/:other_user_id/details", conversationHandler.GetConversationDetails)
		// Kullanıcı-bazlı sesli mesaj izni (override). Global ayar korunur.
		api.POST("/voice-permission", messageHandler.SetVoiceOverride)
		api.POST("/conversations/:other_user_id/archive", conversationHandler.ArchiveConversation)
		api.POST("/conversations/:other_user_id/unarchive", conversationHandler.UnarchiveConversation)
		api.POST("/conversations/:other_user_id/pin", conversationHandler.PinConversation)
		api.POST("/conversations/:other_user_id/unpin", conversationHandler.UnpinConversation)
		api.POST("/conversations/:other_user_id/nickname", conversationHandler.SetNickname)
		api.DELETE("/conversations/:other_user_id/nickname", conversationHandler.ClearNickname)
		api.POST("/conversations/:other_user_id/wallpaper", conversationHandler.SetWallpaper)
		api.DELETE("/conversations/:other_user_id/wallpaper", conversationHandler.ClearWallpaper)
		api.GET("/conversations/:other_user_id/starred", messageHandler.GetStarredMessages)
		api.POST("/conversations/:other_user_id/mute", conversationHandler.MuteConversation)

		api.POST("/conversations/:other_user_id/unmute", conversationHandler.UnmuteConversation)
		// Zəng səssiz (calls DnD) — mesaj mute-dən ayrı.
		api.POST("/conversations/:other_user_id/calls-mute", conversationHandler.CallsMuteConversation)
		api.POST("/conversations/:other_user_id/calls-unmute", conversationHandler.CallsUnmuteConversation)
		api.POST("/conversations/:other_user_id/screenshot-protection", conversationHandler.ToggleScreenshotProtection)
		api.GET("/conversations/:other_user_id/screenshot-protection", conversationHandler.GetScreenshotProtectionStatus)

		// ── GROUP: Grup yönetimi ─────────────────────────────────────────
		api.POST("/groups", groupHandler.CreateGroup)
		api.GET("/groups", groupHandler.GetMyGroups)
		api.POST("/groups/join/:token", groupHandler.JoinByToken)
		// Dəvət linki önizləməsi — qoşulmazdan əvvəl qrup adı/avatar/üzvlər.
		api.GET("/groups/join/:token/preview", groupHandler.PreviewByToken)
		// Pending dəvəti qəbul et / rədd et (üzv əlavə etmə onay axını).
		api.POST("/groups/:conversation_id/invite/accept", groupHandler.AcceptInvite)
		api.POST("/groups/:conversation_id/invite/decline", groupHandler.DeclineInvite)
		api.POST("/groups/:conversation_id/leave", groupHandler.LeaveGroup)
		api.POST("/groups/:conversation_id/kick/:user_id", groupHandler.KickMember)
		api.PUT("/groups/:conversation_id/role/:user_id", groupHandler.ChangeRole)
		api.GET("/groups/:conversation_id/members", groupHandler.GetMembers)
		api.POST("/groups/:conversation_id/invite-token/refresh", groupHandler.RefreshInviteToken)

		api.GET("/groups/:conversation_id", groupHandler.GetGroupDetail)
		api.POST("/groups/:conversation_id/members", groupHandler.AddMembers)
		api.POST("/groups/:conversation_id/mute", groupHandler.MuteGroup)
		api.POST("/groups/:conversation_id/unmute", groupHandler.UnmuteGroup)
		api.POST("/groups/:conversation_id/pin", groupHandler.PinGroup)
		api.POST("/groups/:conversation_id/unpin", groupHandler.UnpinGroup)
		api.POST("/groups/:conversation_id/archive", groupHandler.ArchiveGroup)
		api.POST("/groups/:conversation_id/unarchive", groupHandler.UnarchiveGroup)
		api.POST("/groups/:conversation_id/wallpaper", groupHandler.SetGroupWallpaper)
		api.POST("/groups/:conversation_id/clear", groupHandler.ClearGroupChat)
		api.PUT("/groups/:conversation_id", groupHandler.UpdateGroup)
		// Qrup icazələri (admin: mesaj/media/gif/səs/circle-video aç-bağla)
		api.GET("/groups/:conversation_id/permissions", groupHandler.GetGroupPermissions)
		api.PUT("/groups/:conversation_id/permissions", groupHandler.UpdateGroupPermissions)

		// ── ROOMS: açıq (public) söhbət otaqları ─────────────────────────
		// Oxumaq üçün üzvlük yoxdur; yazmaq üçün tək-klik join. Guest olmaz.
		api.GET("/rooms", roomHandler.ListRooms)
		api.GET("/rooms/my", roomHandler.GetMyRooms) // Söhbətlər siyahısı (join olunmuşlar)
		// Rooms the user hid + the post share sheet's room list.
		api.GET("/rooms/hidden", roomHandler.GetHiddenRooms)
		api.GET("/rooms/share-targets", roomHandler.GetRoomShareTargets)
		api.POST("/rooms", roomHandler.CreateRoom)
		api.GET("/rooms/:room_id", roomHandler.GetRoom)
		api.PUT("/rooms/:room_id", roomHandler.UpdateRoom) // admin redaktə (ad/təsvir/avatar)
		api.POST("/rooms/:room_id/join", roomHandler.JoinRoom)
		api.POST("/rooms/:room_id/leave", roomHandler.LeaveRoom)
		api.POST("/rooms/:room_id/freeze", roomHandler.FreezeRoom)
		api.DELETE("/rooms/:room_id", roomHandler.DeleteRoom)
		api.PUT("/rooms/:room_id/admin/:user_id", roomHandler.SetAdmin)
		api.GET("/rooms/:room_id/members", roomHandler.GetRoomMembers) // detay səhifəsi (group parite)
		// Admin moderation: kick (= ban), write block, room switches (screenshots, lock).
		api.DELETE("/rooms/:room_id/members/:user_id", roomHandler.KickRoomMember)
		api.PUT("/rooms/:room_id/members/:user_id/write-block", roomHandler.SetRoomWriteBlock)
		api.PUT("/rooms/:room_id/settings", roomHandler.UpdateRoomSettings)
		// Banned users (admins only): list + lift a ban.
		api.GET("/rooms/:room_id/bans", roomHandler.GetRoomBans)
		api.DELETE("/rooms/:room_id/bans/:user_id", roomHandler.UnbanRoomUser)
		// Per-user hide (the room shows nowhere until unhidden).
		api.POST("/rooms/:room_id/hide", roomHandler.HideRoom)
		api.POST("/rooms/:room_id/unhide", roomHandler.UnhideRoom)
		// Member-only message search.
		api.GET("/rooms/:room_id/messages/search", roomHandler.SearchRoomMessages)
		api.GET("/rooms/:room_id/messages", roomHandler.GetRoomMessages)
		api.POST("/rooms/:room_id/messages", roomHandler.SendRoomMessage)
		api.DELETE("/rooms/:room_id/messages", roomHandler.ClearRoomMessages) // admin: hamı üçün bütün mesajlar
		api.DELETE("/rooms/:room_id/messages/:message_id", roomHandler.DeleteRoomMessage)
		api.PUT("/rooms/:room_id/messages/:message_id", roomHandler.EditRoomMessage) // öz mesajını redaktə et
		// Mesaj reaksiyası (emoji) — group chat paritesi.
		api.POST("/rooms/:room_id/messages/:message_id/reaction", roomHandler.SetRoomReaction)
		api.GET("/rooms/:room_id/messages/:message_id/reactions", roomHandler.GetRoomMessageReactions)
		// Per-user Söhbətlər-siyahısı əməliyyatları (group chat paritesi).
		api.POST("/rooms/:room_id/mark-read", roomHandler.MarkRoomRead)
		api.POST("/rooms/:room_id/mute", roomHandler.MuteRoom)
		api.POST("/rooms/:room_id/unmute", roomHandler.UnmuteRoom)
		api.POST("/rooms/:room_id/archive", roomHandler.ArchiveRoom)
		api.POST("/rooms/:room_id/unarchive", roomHandler.UnarchiveRoom)
		api.POST("/rooms/:room_id/pin", roomHandler.PinRoom)
		api.POST("/rooms/:room_id/unpin", roomHandler.UnpinRoom)

		// ── GROUP: Mesajlar ──────────────────────────────────────────────
		api.POST("/groups/:conversation_id/messages", groupMsgHandler.SendGroupMessage)
		api.GET("/groups/:conversation_id/messages", groupMsgHandler.GetGroupMessages)
		// Qrupu REST ilə oxundu işarələ — WS/GetGroupMessages oxundu yolu ilə
		// eyni iş (message_reads + last_read + group_message_read event-i).
		api.POST("/groups/:conversation_id/mark-read", groupMsgHandler.MarkGroupConversationRead)
		api.GET("/groups/:conversation_id/starred", groupMsgHandler.GetGroupStarred)
		api.GET("/groups/messages/:message_id/reads", groupMsgHandler.GetMessageReads)
		api.DELETE("/groups/messages/:message_id", groupMsgHandler.DeleteGroupMessage)
		api.PUT("/groups/messages/:message_id", groupMsgHandler.EditGroupMessage)
		api.POST("/groups/messages/:message_id/star", groupMsgHandler.ToggleGroupStar)
		api.POST("/groups/messages/:message_id/reaction", groupMsgHandler.SetGroupReaction)
		// 📌 Mesaj sabitləmə (yalnız admin; qrupda TƏK pin — yenisi əvəz edir)
		api.POST("/groups/messages/:message_id/pin", groupMsgHandler.PinGroupMessage)
		api.POST("/groups/messages/:message_id/unpin", groupMsgHandler.UnpinGroupMessage)
		// ① "Bir dəfə bax" media açıldı (qrup) — hər üzv bir dəfə;
		// group_message_edited WS event-i ilə bütün üzvlərə yayılır.
		api.POST("/groups/messages/:message_id/view-once-opened", groupMsgHandler.MarkGroupViewOnceOpened)

		// ── Live yayın ───────────────────────────────────────────────────
		api.GET("/live-rooms/:room_id/messages", liveHub.GetLiveRoomMessages)
		api.GET("/live-rooms/:room_id/reactions", liveHub.GetLiveRoomReactions)
		api.POST("/live-rooms/:room_id/ask-question", liveHub.AskQuestion)
		api.POST("/live-rooms/:room_id/question-vote", liveHub.CastQuestionVote)
		api.POST("/live-rooms/:room_id/mafia/start", liveHub.StartMafia)

		// ── WebSocket bilgi endpoint'leri ────────────────────────────────
		api.GET("/online-users", func(c *gin.Context) {
			onlineUsers := wsHub.GetConnectedUsers()
			c.JSON(http.StatusOK, gin.H{
				"online_users": onlineUsers,
				"count":        len(onlineUsers),
			})
		})

		api.GET("/user-online/:user_id", func(c *gin.Context) {
			userID := c.Param("user_id")
			var targetUserID uint64
			if parsedID, err := strconv.ParseUint(userID, 10, 32); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "Geçersiz kullanıcı ID"})
				return
			} else {
				targetUserID = parsedID
			}

			isOnline := wsHub.IsUserOnline(uint(targetUserID))
			c.JSON(http.StatusOK, gin.H{
				"user_id":   uint(targetUserID),
				"is_online": isOnline,
			})
		})
	}

	// Internal routes (Laravel-dən çağrılır)
	//
	// Issue 63 (konfiq tərəfi): `INTERNAL_SECRET` TƏYİN EDİLMƏYİBSƏ hər iki
	// tərəf boş olur və `subtle.ConstantTimeCompare([]byte(""), []byte(""))`
	// 1 QAYTARIR — yəni başlığı ÜMUMİYYƏTLƏ göndərməyən İSTƏNİLƏN istək
	// /internal/* marşrutlarından keçirdi. Bu marşrutlar inzibati
	// əməliyyatlardır (otağı bitir, chat təmizlə, kick/mute, shadow-ban,
	// çağrı siqnalı, XMPP auth) — konfiq unudulduqda internetə açıq qalırdı.
	//
	// FAIL-CLOSED: sirr boşdursa marşrutlar TAMAMİLƏ bağlanır (hər istək 401)
	// və başlanğıcda uca səslə loglanır ki, səbəb dərhal görünsün.
	internalSecretSet := strings.TrimSpace(cfg.InternalSecret) != ""
	if !internalSecretSet {
		log.Println("🔴 TƏHLÜKƏSİZLİK: INTERNAL_SECRET TƏYİN EDİLMƏYİB (və ya boşdur) — " +
			"/internal/* marşrutlarının HAMISI bağlandı, hər istək 401 alacaq. " +
			"Laravel→Go inteqrasiyası (live otaq idarəsi, çağrı siqnalı, XMPP auth) " +
			"İŞLƏMƏYƏCƏK. Dəyəri mühit dəyişənlərinə əlavə edin.")
	}
	internal := router.Group("/internal")
	internal.Use(func(c *gin.Context) {
		// Boş sirr = qapı bağlı. Müqayisəyə heç düşmürük ki, "boş == boş"
		// halı təsadüfən icazə verməsin.
		if !internalSecretSet {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			c.Abort()
			return
		}
		secret := c.GetHeader("X-Internal-Secret")
		// Issue 63: sabit-zamanlı müqayisə. Adi `!=` ilk fərqli baytda qısa
		// qapanır və nəzəri olaraq sirri bayt-bayt bərpa etməyə imkan verir.
		// Bir sətirlik dəyişiklik — praktik risk aşağı olsa da səbəb yoxdur.
		if subtle.ConstantTimeCompare([]byte(secret), []byte(cfg.InternalSecret)) != 1 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			c.Abort()
			return
		}
		c.Next()
	})
	{
		internal.POST("/live-rooms/:room_id/force-end", liveHub.ForceEndRoom)
		internal.POST("/live-rooms/:room_id/clear-chat", liveHub.ClearChat)
		internal.POST("/live-rooms/:room_id/kick/:user_id", liveHub.KickUser)
		internal.POST("/live-rooms/:room_id/mute/:user_id", liveHub.MuteUser)
		internal.POST("/live-rooms/:room_id/unmute/:user_id", liveHub.UnmuteUser)
		// Shadow ban (live_spam) statusunu real-time sinxronlaşdırır.
		// Body: {"live_spam": true|false}. Filament users.live_spam-ı
		// dəyişdikdən sonra bu endpoint-i çağırmalıdır ki, otaqda
		// olan client-lər dərhal yenilənsin (reconnect gözləmədən).
		internal.POST("/users/:user_id/live-spam", liveHub.SetLiveSpam)

		// TƏK-CANLI-PER-USER + cihaz köçürməsi (piokio_live Join bunları çağırır).
		// precheck: user başqa cihazda canlıdırmı (allow/transfer/blocked);
		// transfer/request: aktiv cihaza 4-rəqəmli kod göndər;
		// transfer/confirm: kodu doğrula → köhnə cihazı çıxar, rolu qaytar;
		// switch: cari canlını məcburən bağla ("bağlayıb keç").
		internal.POST("/live/precheck", liveHub.PrecheckLive)
		internal.POST("/live/transfer/request", liveHub.RequestXfer)
		internal.POST("/live/transfer/confirm", liveHub.ConfirmXferInternal)
		internal.POST("/live/switch", liveHub.SwitchLiveInternal)

		// 1:1 sesli arama sinyali (Laravel → online callee/caller WS).
		internal.POST("/calls/signal", wsHub.HandleCallSignal)
		// Çağrı bitdikdə conversation-a kalıcı "call" mesajı.
		internal.POST("/calls/message", wsHub.HandleCallMessage)
		// Chat streak events from piokio_community (restore) → WS `chat_streak`.
		internal.POST("/chat-streak/notify", wsHub.RelayChatStreak)

		// XMPP client auth callback (ejabberd → Go, validates the JWT). Used in
		// PHASE 2 when native XMPP clients connect; harmless when XMPP disabled.
		internal.POST("/xmpp/auth", xmppBridge.AuthHandler(cfg.JWTSecret))

		// Issue 62: spam-ban keşini məcburi təmizləmək/yeniləmək.
		// Laravel banUser/unbanUser-dən sonra çağırır; keş yazısı uğursuz
		// olsa belə messenger tərəf dərhal düzgün dəyəri görür.
		// Bax handlers/internal_spam_ban.go.
		internal.POST("/users/:user_id/spam-ban/invalidate", handlers.InvalidateSpamBanCache)
	}

	// Watch party REST (JWT group) + Filament hooks (internal group).
	watchModule.RegisterRoutes(api, internal)

	// Game alerts REST (JWT group) + piokio_game's signed signal (bare router).
	gameAlerts.RegisterRoutes(api, router)

	// Public routes
	router.GET("/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"message": "pong running"})
	})

	router.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status":    "healthy",
			"database":  "connected",
			"websocket": "running",
		})
	})

	router.GET("/ws-status", func(c *gin.Context) {
		onlineUsers := wsHub.GetConnectedUsers()
		c.JSON(http.StatusOK, gin.H{
			"connected_users": wsHub.GetConnectedUsersCount(),
			"online_user_ids": onlineUsers,
			"status":          "running",
			"websocket_url":   "/ws",
			"live_websocket":  "/ws/live",
			"supported_message_types": []string{
				"ping",
				"typing",
				"typing_stop",
				"recording",
				"recording_stop",
				"get_online_users",
			},
			"broadcasted_message_types": []string{
				"new_message",
				"message_read",
				"message_deleted",
				"user_status",
				"user_typing",
				"history_message",
				"history_loaded",
				"online_users",
				"new_group_message",
				"group_message_read",
				"group_message_deleted",
				"group_message_edited",
				"group_reaction_updated",
				"group_member_joined",
				"group_member_left",
				"group_member_kicked",
				"group_kicked",
				"group_added",
				"group_role_changed",
				"pong",
			},
		})
	})

	log.Printf("Sunucu %s portunda başlatılıyor...", cfg.Port)
	log.Println("🚀 API Endpoints:")
	log.Println("  POST   /api/v1/messages                              - DM mesaj gönder")
	log.Println("  GET    /api/v1/messages/:user_id                     - DM mesajları getir")
	log.Println("  PUT    /api/v1/messages/:message_id/read             - Okundu işaretle")
	log.Println("  DELETE /api/v1/messages/:message_id                  - Mesajı sil")
	log.Println("  GET    /api/v1/conversations                         - DM sohbet listesi")
	log.Println("  GET    /api/v1/unread-count                          - Okunmamış sayısı")
	log.Println("  POST   /api/v1/groups                                - Grup oluştur")
	log.Println("  GET    /api/v1/groups                                - Gruplarım")
	log.Println("  POST   /api/v1/groups/join/:token                    - Token ile katıl")
	log.Println("  POST   /api/v1/groups/:id/leave                      - Gruptan ayrıl")
	log.Println("  POST   /api/v1/groups/:id/kick/:user_id              - Üye çıkar")
	log.Println("  PUT    /api/v1/groups/:id/role/:user_id              - Rol değiştir")
	log.Println("  GET    /api/v1/groups/:id/members                    - Üye listesi")
	log.Println("  POST   /api/v1/groups/:id/invite-token/refresh       - Token yenile")
	log.Println("  POST   /api/v1/groups/:id/messages                   - Grup mesaj gönder")
	log.Println("  GET    /api/v1/groups/:id/messages                   - Grup mesajları")
	log.Println("  GET    /api/v1/groups/messages/:message_id/reads     - Kimler gördü")
	log.Println()
	log.Println("🔌 WebSocket:")
	log.Println("  GET  /ws?token=JWT_TOKEN")
	log.Println("  GET  /ws/live?room_id=ID&token=JWT_TOKEN")

	// ── `router.Run()` YERİNƏ AÇIQ KONFİQURASİYALI `http.Server` ────────────
	//
	// ÖNCE: `router.Run()` daxildə `&http.Server{Addr, Handler}` qurur — YƏNİ
	// BÜTÜN ZAMAN LİMİTLƏRİ SIFIR (sonsuz):
	//   • ReadHeaderTimeout = 0 → başlıqları damla-damla göndərən bir bağlantı
	//     goroutine-i və soketi ƏBƏDİ tutur (Slowloris sinfi);
	//   • IdleTimeout = 0       → keep-alive bağlantıları heç vaxt yığışdırılmır
	//     → fayl deskriptorları sızır.
	//
	// SONRA: aşağıdakı limitlər. WebSocket üçün TƏHLÜKƏSİZDİR, çünki
	// `upgrader.Upgrade` bağlantını "hijack" edir və o andan sonra
	// `http.Server` deadline-ları TƏTBİQ OLUNMUR; WS öz deadline-larını
	// idarə edir (`hub.go` readPump/writePump).
	//
	// ⚠️ `WriteTimeout` QƏSDƏN 0 SAXLANILIR. Sıfırdan fərqli olsaydı, upgrade
	// cavabı yazılan anda işə düşən deadline uzun-ömürlü WS bağlantısını
	// kəsərdi. Bu sətri dəyişməyin.
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second, // Slowloris qapısı
		ReadTimeout:       60 * time.Second, // gövdə oxuma (upload-lar öz limitini qoyur)
		WriteTimeout:      0,                // ⚠️ WS üçün 0 QALMALIDIR
		IdleTimeout:       120 * time.Second,
	}

	// ── DEPLOY 3 / DM-S2: DÜZGÜN KAPANIŞ ───────────────────────────────────
	//
	// ÖNCE: `ListenAndServe` ana goroutine'i bloke ediyordu; SIGTERM gelince
	// proses ANINDA ölüyordu. Sonuç: her deploy'da bağlı olan HERKESİN soketi
	// close frame'siz kopuyor, istemci bunu hata sayıp yeniden bağlanma
	// merdivenine (backoff) giriyordu — kullanıcı 1-5 saniye "bağlanıyor"
	// görüyordu. Uçuştaki HTTP istekleri de yarıda kesiliyordu.
	//
	// SONRA: sunucu ayrı goroutine'de koşar, ana goroutine sinyali bekler.
	// Sinyalde önce WebSocket'ler düzgün kapatılır (close frame + presence),
	// sonra HTTP sunucusu uçuştaki istekleri bitirir.
	//
	// GRACEFUL_SHUTDOWN_SECONDS ile süre ayarlanabilir (varsayılan 15 sn).
	// Orkestratörünüzün `terminationGracePeriodSeconds`/`stop_grace_period`
	// değerinin BUNDAN BÜYÜK olması gerekir, yoksa SIGKILL araya girer.
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Sunucu başlatma hatası: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	sig := <-quit
	log.Printf("🛑 %s alındı — düzgün kapanış başlıyor", sig)

	graceSeconds := 15
	if v := os.Getenv("GRACEFUL_SHUTDOWN_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			graceSeconds = n
		}
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(
		context.Background(), time.Duration(graceSeconds)*time.Second)
	defer cancelShutdown()

	// 1) WebSocket'ler: close frame + presence. (Hijack edilmiş bağlantılar
	//    `http.Server` tarafından izlenmez, bu yüzden ÖNCE burası kapatılır.)
	wsHub.Shutdown(shutdownCtx)

	// 2) HTTP: yeni bağlantı kabul etme, uçuştakileri bitir.
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("⚠️ HTTP kapanışı temiz bitmedi: %v", err)
	}
	log.Printf("✅ Kapanış tamamlandı")
}
