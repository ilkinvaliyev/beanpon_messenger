package websocket

import (
	"beanpon_messenger/database"
	"beanpon_messenger/models"
	"beanpon_messenger/utils"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"log"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type LiveRoomClient struct {
	Hub        *LiveHub
	Conn       *websocket.Conn
	UserID     uint
	RoomID     uint
	Role       string
	Name       string
	Username   string
	Avatar     *string
	AvatarType *string
	IsGhost    bool
	// LiveSpam — shadow ban. Əgər true-dursa, bu user-in göndərdiyi
	// chat_message / broadcast_request / reaction event-ləri otaqdaki
	// digər istifadəçilərə YAYIMLANMIR. User isə özü mesajları görür və
	// heç bir error / status almır (silent drop) — özünü bloklanmış kimi
	// hiss etməsin deyə.
	LiveSpam bool
	// IsAdmin — platforma admini (users.is_admin). Admin otağın host-u
	// OLMASA belə host-səviyyəli moderasiya səlahiyyətinə malikdir:
	// chat təmizləmə, speaker/viewer çıxarma, mute, oyun idarəsi.
	// Bağlantı qurulan an bir dəfə oxunur (HandleWebSocket). Laravel
	// LiveResource-dakı admin yoxlamasının real-time WS qarşılığıdır.
	IsAdmin bool
	Send    chan []byte

	// closeOnce/done — Issue 23 naxışı (bax websocket/hub.go Client).
	//
	// `Send` kanalı ARTIQ HEÇ VAXT bağlanmır; bağlanma siqnalı `done`-dur.
	// Əvvəl `close(client.Send)` həm `Unregister` budağında (yazma kilidi
	// altında), həm də ONLARLA "yavaş istehlakçı" `default:` budağında
	// (kilidsiz və ya yalnız RLock altında) çağırılırdı. İki nəticə:
	//   • İKİQAT close → panic → bütün proses çökür;
	//   • bir goroutine bağlayarkən digəri həmin kanala yazır →
	//     "send on closed channel" → yenə tam proses çöküşü.
	// Fan-out kilid ALTINDAN çıxarıldıqda bu pəncərə daha da genişləyirdi,
	// ona görə hub.go-dakı eyni qoruma buraya da gətirildi: `Send`-ə paralel
	// non-blocking yazımlar həmişə təhlükəsizdir, writePump isə `done` ilə
	// dayanır.
	closeOnce sync.Once
	done      chan struct{}

	// JoinedAt — bu client-in canlı otağa qoşulma anı (UTC). Ayrılanda
	// (Unregister) müddət hesablanıb Günün Kartının günlük live_seconds-una
	// əlavə olunur. Host/broadcaster/audience fərq etməz — hamı bu WS axını ilə
	// qoşulur. Register-də təyin olunur.
	JoinedAt time.Time

	// deliberateClose — readPump təyin edir: client TƏMİZ close (1000 normal /
	// 1001 goingAway) göndəribsə true = QƏSDƏN çıxış. Host üçün: qəsdən çıxış →
	// otaq DƏRHAL bağlanır; qeyri-normal qopma (zəif internet / 1006 / timeout)
	// → grace tətbiq olunur (bax scheduleHostGraceEnd). Default false = grace.
	deliberateClose bool

	// DeviceID / Platform — canlı sessiya reyestrini (tək-canlı-per-user) idarə
	// etmək üçün: WS-ə qoşulanda query-dən oxunur (?device_id=…&platform=…).
	// DeviceID eyni cihazın yenidən-qoşulmasını YENİ cihazdan ayırır — köçürmə
	// (transfer) yalnız FƏRQLİ cihaz gələndə tələb olunur.
	DeviceID string
	Platform string

	// transferring — bu client cihaz-köçürməsi (transfer) səbəbilə bağlanır.
	// true olduqda Unregister host üçün otağı DƏRHAL bağlamır (deliberate close
	// olsa belə) — grace planlayır ki, yeni cihaz host kimi qoşulub davam etsin.
	transferring atomic.Bool

	// lastSeen — bu bağlantıdan SON dəfə nə vaxt bir şey oxundu (mesaj və ya
	// WS pong), UnixNano. readPump yazır; canlılıq yoxlaması (liveClientAlive)
	// oxuyur. Yarı-açıq ("zombi") bağlantını canlıdan ayırmaq üçündür.
	lastSeen atomic.Int64

	// probe — dərhal bir WS ping göndərmək istəyi (writePump icra edir; conn-a
	// yalnız o yazır). Buferli (1): gözləyən istək varsa ikincisi atılır.
	probe chan struct{}
}

// Canlı WS sağlamlıq parametrləri.
//
// ƏVVƏL: server oxuma tərəfində HEÇ BİR deadline qoymurdu. İnterneti birdən
// kəsilən (və ya tətbiqi öldürülən) client-in bağlantısı serverdə dəqiqələrlə
// "açıq" qalırdı (TCP özü xəbər verənə qədər). Nəticə: `liveUsers` reyestrində
// ölü sessiya qalırdı və istifadəçi yenidən girmək istəyəndə precheck onu
// "başqa cihazda canlıdır" sayıb 409 qaytarırdı — "3-4 dəfə cəhd etməli
// oluruq" şikayətinin kök səbəbi.
//
// İNDİ: server hər livePingPeriod-da WS ping göndərir; client (iOS URLSession,
// Android OkHttp, Flutter dart:io) avtomatik pong qaytarır. liveReadWait
// ərzində nə pong, nə mesaj gəlməsə bağlantı ölü sayılıb bağlanır. Bu
// QEYRİ-NORMAL qopmadır (deliberateClose=false) → host üçün yenə grace işləyir.
const (
	livePingPeriod = 20 * time.Second
	liveReadWait   = 65 * time.Second // 3 buraxılmış ping + ehtiyat
	liveWriteWait  = 10 * time.Second
	liveProbeWait  = 1500 * time.Millisecond
)

// touch — bağlantıdan nəsə oxundu: lastSeen-i yenilə.
func (c *LiveRoomClient) touch() {
	c.lastSeen.Store(time.Now().UnixNano())
}

// liveClientAlive — qeydiyyatdakı sessiya HƏQİQƏTƏN canlıdırmı? Dərhal bir WS
// ping göndərir və liveProbeWait ərzində cavab (pong / istənilən mesaj)
// gözləyir. Canlı client RTT qədər vaxtda cavab verir; zombi heç vaxt vermir.
func (h *LiveHub) liveClientAlive(c *LiveRoomClient) bool {
	if c == nil {
		return false
	}
	before := c.lastSeen.Load()
	if c.probe != nil {
		select {
		case c.probe <- struct{}{}:
		default:
		}
	}
	deadline := time.Now().Add(liveProbeWait)
	for time.Now().Before(deadline) {
		select {
		case <-c.done:
			return false
		case <-time.After(100 * time.Millisecond):
		}
		if c.lastSeen.Load() != before {
			return true
		}
	}
	return false
}

// closeSend — client-i təhlükəsiz (idempotent) bağlayır: `Send`-i DEYİL,
// `done`-u bağlayır. İstənilən qədər, istənilən goroutine-dən çağırıla bilər.
func (c *LiveRoomClient) closeSend() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		if c.done != nil {
			close(c.done)
		}
	})
}

// liveRoomSnapshot — otaq client-lərinin KİLİD ALTINDA götürülmüş nüsxəsi.
//
// Issue 23 (hub.go-dakı `statusTargetsLocked` ilə eyni səbəb): fan-out
// `h.mu.RLock()` altında edilirdi — yəni bir yavaş/tıxanmış client üçün
// `select` gözləməsi və N addımlıq döngü boyunca BÜTÜN hub (register,
// unregister, hər `handleEvent`) dondurulurdu. İndi kilid altında yalnız
// göstəricilər kopyalanır (sabit və qısa iş), kanal yazıları kilid
// BURAXILDIQDAN sonra baş verir.
func (h *LiveHub) liveRoomSnapshot(roomID uint) []*LiveRoomClient {
	h.mu.RLock()
	room, ok := h.rooms[roomID]
	if !ok {
		h.mu.RUnlock()
		return nil
	}
	out := make([]*LiveRoomClient, 0, len(room))
	for _, c := range room {
		out = append(out, c)
	}
	h.mu.RUnlock()
	return out
}

// canModerate — bu client otaqda host-səviyyəli moderasiya əməliyyatı
// (chat_clear, kick, mute, transfer, oyun idarəsi) edə bilərmi?
// Otağın əsl host-u VƏ YA platforma admini icazəlidir. nil client
// (məs. obyekt tapılmadı) heç vaxt icazəli deyil.
func (c *LiveRoomClient) canModerate() bool {
	return c != nil && (c.Role == "host" || c.IsAdmin)
}

// visibleCount — otaqdakı ghost və live_spam olmayan istifadəçilərin
// sayını qaytarır. Çağıran tərəf h.mu lock-u tutmalıdır (RLock kifayətdir).
func (h *LiveHub) visibleCount(roomID uint) int {
	count := 0
	if room, ok := h.rooms[roomID]; ok {
		for _, c := range room {
			if !c.IsGhost && !c.LiveSpam {
				count++
			}
		}
	}
	return count
}

type LiveHub struct {
	rooms          map[uint]map[uint]*LiveRoomClient
	reactionBuffer map[uint]map[uint]map[string]uint64
	// questionVotes — Ok-Nok sualları üçün WS-only (yaddaşda) səsvermə.
	// roomID → questionID → userID → "ok"|"nok". Yeni sual gələndə və ya
	// otaq boşalanda sıfırlanır. DB-yə yazılmır (keçici).
	questionVotes map[uint]map[uint]map[uint]string
	Register      chan *LiveRoomClient
	Unregister    chan *LiveRoomClient
	Broadcast     chan *LiveMessageEvent
	mu            sync.RWMutex

	// hostGrace — otaq başına planlanmış host-qopma grace taymeri
	// (roomID → timer). Host qeyri-normal qopanda otaq DƏRHAL bağlanmır;
	// hostGraceWindow gözlənilir. Host qayıtsa (Register) taymer ləğv olunur.
	// `graceMu` ilə qorunur (h.mu-dan AYRI — grace callback h.mu-nu tutur).
	hostGrace map[uint]*time.Timer
	graceMu   sync.Mutex

	// liveUsers — TƏK-CANLI-PER-USER reyestri: userID → onun cari canlı client-i
	// (hansı otaq/rol/cihaz). `h.mu` ilə qorunur (rooms ilə eyni ömür: Register
	// yazır, Unregister silir). piokio_live Join precheck bunu daxili API ilə
	// oxuyur: user başqa cihazda canlıdırsa → köçürmə / blok.
	liveUsers map[uint]*LiveRoomClient

	// xfers — gözləyən cihaz-köçürmə kodları: userID → 4-rəqəmli kod qeydi.
	// Yeni cihaz köçürmə istəyəndə yaranır (120s), təsdiqdə/ləğvdə silinir.
	// `xferMu` ilə qorunur (h.mu-dan AYRI — qısa ömürlü, hot-path deyil).
	xfers  map[uint]*xferEntry
	xferMu sync.Mutex
}

// xferEntry — bir istifadəçi üçün gözləyən canlı-köçürmə kodu.
type xferEntry struct {
	Code      string    // 4 rəqəm
	RoomID    uint      // hansı otağa köçürülür (cari aktiv otaq)
	Role      string    // köçürmə anındakı rol (host/broadcaster/audience)
	ExpiresAt time.Time // 120s
}

type LiveMessageEvent struct {
	Type     string          `json:"type"`
	SenderID uint            `json:"sender_id"`
	RoomID   uint            `json:"room_id"`
	Data     json.RawMessage `json:"data"`
}

func NewLiveHub() *LiveHub {
	return &LiveHub{
		rooms:          make(map[uint]map[uint]*LiveRoomClient),
		reactionBuffer: make(map[uint]map[uint]map[string]uint64),
		questionVotes:  make(map[uint]map[uint]map[uint]string),
		Register:       make(chan *LiveRoomClient),
		Unregister:     make(chan *LiveRoomClient),
		Broadcast:      make(chan *LiveMessageEvent),
		hostGrace:      make(map[uint]*time.Timer),
		liveUsers:      make(map[uint]*LiveRoomClient),
		xfers:          make(map[uint]*xferEntry),
	}
}

// ─── HOST QOPMA TOLERANSI (grace) ───────────────────────────────────────────
// Host-un WS-i QEYRI-NORMAL qopanda (zəif internet, arxa plan, 1006, ping
// timeout) otağı DƏRHAL bitirmirik: hostGraceWindow gözləyirik. Host bu müddətdə
// qayıtsa (Register) grace ləğv olunur və yayın davam edir; qayıtmasa otaq
// bağlanır. QƏSDƏN çıxış (WS goingAway) və admin/host END (ForceEndRoom / REST)
// isə dərhal bağlayır. Bu, piokio_live-dakı 90s LiveKit grace-i ilə eyni
// fəlsəfədir — otağın həyat dövrü bu iki grace-aware servisə məxsusdur, Laravel
// LiveKit webhook-u artıq otağı bitirmir.
const hostGraceWindow = 90 * time.Second

// scheduleHostGraceEnd — host qeyri-normal qopanda otağı gecikmə ilə bağlamağı
// planlayır. Eyni otaq üçün ikinci çağırış no-op-dur (ilk taymer onsuz da yoxlayır).
func (h *LiveHub) scheduleHostGraceEnd(roomID, hostUID uint) {
	h.graceMu.Lock()
	if _, busy := h.hostGrace[roomID]; busy {
		h.graceMu.Unlock()
		return
	}
	t := time.AfterFunc(hostGraceWindow, func() {
		h.graceMu.Lock()
		delete(h.hostGrace, roomID)
		h.graceMu.Unlock()

		// Cari host-u DB-dən oxu (bu arada transfer ola bilər) və qoşulu olub-
		// olmadığını yoxla. Host (və ya yeni host) qayıdıbsa → yayın davam edir.
		var curHost uint
		database.DB.Raw("SELECT host_user_id FROM live_rooms WHERE id = ?", roomID).Scan(&curHost)
		if curHost != 0 && h.hostConnected(roomID, curHost) {
			log.Printf("live grace cancel room=%d — host returned", roomID)
			return
		}
		log.Printf("live grace expired room=%d — host gone, ending room", roomID)
		h.endLiveRoom(roomID, "host_gone")
	})
	h.hostGrace[roomID] = t
	h.graceMu.Unlock()
	log.Printf("live grace start room=%d host=%d — ends in %s unless host returns", roomID, hostUID, hostGraceWindow)
}

// cancelHostGraceEnd — planlanmış grace-i ləğv edir (host qayıtdı / otaq qəti bağlandı).
func (h *LiveHub) cancelHostGraceEnd(roomID uint) {
	h.graceMu.Lock()
	if t, ok := h.hostGrace[roomID]; ok {
		t.Stop()
		delete(h.hostGrace, roomID)
		log.Printf("live grace cancelled room=%d", roomID)
	}
	h.graceMu.Unlock()
}

// hostConnected — verilən istifadəçi hazırda otağa WS ilə qoşuludurmu.
func (h *LiveHub) hostConnected(roomID, hostUID uint) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if room, ok := h.rooms[roomID]; ok {
		_, ok := room[hostUID]
		return ok
	}
	return false
}

// endLiveRoom — otağı qəti bitir: pending grace-i ləğv et, status=ended
// (yalnız hələ 'live'-dırsa; idempotent), aktiv iştirakçıları left işarələ və
// otaqdakı HAMIYA `ended` (reason + forced:true) yayımla. Grace bitişi, host
// qəsdən çıxışı və admin/host force-end — hamısı bunu çağırır. `forced:true`
// client-ə "bu, host blip-i deyil, qəti bitişdir → dərhal çıx" siqnalıdır.
func (h *LiveHub) endLiveRoom(roomID uint, reason string) {
	h.cancelHostGraceEnd(roomID)

	if err := database.DB.Exec(
		"UPDATE live_rooms SET status = 'ended', ended_at = NOW() WHERE id = ? AND status = 'live'",
		roomID,
	).Error; err != nil {
		log.Printf("❌ endLiveRoom DB update error (room %d): %v", roomID, err)
	}
	database.DB.Exec(
		"UPDATE live_room_participants SET status = 'left', left_at = NOW() WHERE live_room_id = ? AND status = 'active'",
		roomID,
	)

	endedPayload, _ := json.Marshal(map[string]interface{}{
		"type": "ended",
		"data": map[string]interface{}{"reason": reason, "forced": true},
	})
	h.mu.RLock()
	if roomClients, ok := h.rooms[roomID]; ok {
		for _, c := range roomClients {
			select {
			case c.Send <- endedPayload:
			default:
			}
		}
	}
	h.mu.RUnlock()
}

func (h *LiveHub) Run() {
	reactionTicker := time.NewTicker(1500 * time.Millisecond)
	defer reactionTicker.Stop()

	for {
		select {
		case client := <-h.Register:
			// Qoşulma anı — ayrılanda günlük live_seconds hesablamaq üçün.
			client.JoinedAt = time.Now().UTC()
			h.mu.Lock()
			if _, ok := h.rooms[client.RoomID]; !ok {
				h.rooms[client.RoomID] = make(map[uint]*LiveRoomClient)
			}
			h.rooms[client.RoomID][client.UserID] = client
			// Tək-canlı reyestri: bu user-in cari canlı client-i indi budur.
			// (Cihaz köçürməsində köhnə client-i əvəz edir; onun sonrakı
			// Unregister-i `== client` yoxlaması ilə bunu silməyəcək.)
			h.liveUsers[client.UserID] = client
			count := h.visibleCount(client.RoomID)
			h.mu.Unlock()

			// Host geri qoşuldu → planlanmış host-qopma grace-ini ləğv et
			// (yayın davam edir, otaq bağlanmır).
			if client.Role == "host" {
				h.cancelHostGraceEnd(client.RoomID)
			}

			log.Printf("User %d joined Live Room %d as %s (ghost=%v)", client.UserID, client.RoomID, client.Role, client.IsGhost)

			// Ghost user-lər və live_spam (shadow ban) user-ləri üçün
			// qoşulma eventi və viewer count yenilənməsi yayılmır — heç kim
			// onun otaqda olduğunu bilməməlidir. User isə bunu hiss etmir,
			// çünki connect uğurlu qaytarılmışdı.
			if !client.IsGhost && !client.LiveSpam {
				eventData, _ := json.Marshal(map[string]interface{}{"count": count})
				go func(e *LiveMessageEvent) { h.Broadcast <- e }(&LiveMessageEvent{
					Type: "viewer_count_update", RoomID: client.RoomID,
					Data: eventData,
				})

				// Anonim yayın: qoşulma bildirişi də gizlənməlidir — əks halda
				// "X qoşuldu" yazısı kimliyi açıb verirdi. Göndərənin ÖZÜ real
				// adını görür, qalan hər kəsə Anonym#### gedir.
				joinData, _ := json.Marshal(map[string]interface{}{
					"user_id":   client.UserID,
					"user_name": client.Name,
				})
				anonJoinData := joinData
				if _, anonName, isAnon := AnonymizeLiveSender(
					client.RoomID, client.UserID, 0, client.Name,
				); isAnon {
					anonJoinData, _ = json.Marshal(map[string]interface{}{
						"user_id":      0,
						"user_name":    anonName,
						"is_anonymous": true,
					})
				}

				go func(roomID uint, senderID uint, data, anonData json.RawMessage) {
					h.mu.RLock()
					clients := h.rooms[roomID]
					h.mu.RUnlock()

					build := func(d json.RawMessage) []byte {
						p, _ := json.Marshal(map[string]interface{}{
							"type":      "user_joined",
							"sender_id": senderID,
							"room_id":   roomID,
							"data":      d,
						})
						return p
					}
					selfPayload := build(data)
					othersPayload := build(anonData)

					for _, c := range clients {
						payload := othersPayload
						if c.UserID == senderID {
							payload = selfPayload
						}
						select {
						case c.Send <- payload:
						default:
						}
					}
				}(client.RoomID, client.UserID, joinData, anonJoinData)
			}

			// MAFIA: otaqda aktiv mafia oyunu varsa, qoşulan adama fərdi
			// maskalanmış vəziyyəti göndər (reconnect olan oyunçu öz rolunu,
			// yeni girən izləyici yalnız ümumi şəkli görür — buildPublicState).
			go func(roomID, userID uint) {
				if game, ok := loadGame(roomID); ok && game.Phase != MafiaPhaseEnded {
					state := game.buildPublicState(userID)
					data, _ := json.Marshal(state)
					payload, _ := json.Marshal(map[string]interface{}{
						"type":    "mafia_state_sync",
						"room_id": roomID,
						"data":    json.RawMessage(data),
					})
					h.sendToUser(roomID, userID, payload)
				}
			}(client.RoomID, client.UserID)

		case client := <-h.Unregister:
			h.mu.Lock()
			var count int
			roomExists := false
			// stillActive — bu client HƏQİQƏTƏN otaqdan silindimi? Cihaz
			// köçürməsində yeni client köhnəni əvəz edir (rooms[user] artıq yeni
			// pointer-dir); belə halda köhnə client-in gec gələn Unregister-i nə
			// otaqdan (yenini) silməli, nə də otaq həyat dövrünə toxunmalıdır.
			stillActive := false

			if room, ok := h.rooms[client.RoomID]; ok {
				if cur, ok := room[client.UserID]; ok && cur == client {
					delete(room, client.UserID)
					client.closeSend()
					stillActive = true
					log.Printf("User %d left Live Room %d", client.UserID, client.RoomID)
					// Günün Kartı: bu canlı sessiyanın müddətini istifadəçinin
					// günlük live_seconds-una əlavə et (Bakı günlərinə bölərək).
					addDailyLiveTime(client.UserID, client.JoinedAt, time.Now().UTC())
				}
				count = h.visibleCount(client.RoomID)
				roomExists = true
				if len(room) == 0 {
					delete(h.rooms, client.RoomID)
					delete(h.reactionBuffer, client.RoomID)
					delete(h.questionVotes, client.RoomID)
					roomExists = false
				}
			}
			// Tək-canlı reyestrindən yalnız bu client cari qeyddirsə sil (yeni
			// cihaz artıq özünü yazıbsa toxunma).
			if h.liveUsers[client.UserID] == client {
				delete(h.liveUsers, client.UserID)
			}
			h.mu.Unlock()

			// Əvəz edilmiş köhnə client-in çıxışı otaq həyat dövrünə təsir
			// etməməlidir — yalnız həqiqətən aktiv client çıxanda davam et.
			if !stillActive {
				continue
			}

			// Ghost / live_spam user otaqdan ayrılanda viewer count yenilənməsi
			// broadcast olunmur — onun olub-olmaması heç kim üçün
			// görünməməlidir, ona görə sayğac da dəyişməməlidir.
			if roomExists && !client.IsGhost && !client.LiveSpam {
				eventData, _ := json.Marshal(map[string]interface{}{"count": count})
				go func(e *LiveMessageEvent) { h.Broadcast <- e }(&LiveMessageEvent{
					Type: "viewer_count_update", RoomID: client.RoomID,
					Data: eventData,
				})
			}

			// Host devri olduqda client.Role bayatlaya bilər (köçürmə anında
			// otaqda olmayan / pointer-i yenilənməyən köhnə host, yaxud yeni
			// host-un müvəqqəti disconnect-i). Otağı bitirməzdən əvvəl əsl
			// host-u DB-dəki live_rooms.host_user_id ilə təsdiqləyirik —
			// transfer_host bu sütunu yeni host-a yazır. Çıxan istifadəçi
			// artıq host deyilsə, otaq canlı qalır, yalnız o iştirakçı çıxır.
			isRoomHost := false
			if client.Role == "host" {
				var hostUserID uint
				if err := database.DB.Raw(
					"SELECT host_user_id FROM live_rooms WHERE id = ?", client.RoomID,
				).Scan(&hostUserID).Error; err != nil {
					// DB oxunmadısa, köhnə davranışa düşürük (host saymaq).
					log.Printf("❌ DB Read Error (host_user_id): %v", err)
					isRoomHost = true
				} else {
					isRoomHost = hostUserID == client.UserID
				}
			}

			// MAFIA: oyunçu canlıdan çıxsa/çıxarılsa → oyunda ölü sayılır,
			// kartı hamıya açılır. (Host çıxanda oyun onsuz da bitir — aşağıda.)
			if !isRoomHost {
				go h.mafiaHandlePlayerLeft(client.RoomID, client.UserID)
			}

			if isRoomHost {
				if client.deliberateClose && !client.transferring.Load() {
					// Host QƏSDƏN çıxdı (WS goingAway/normal close) → otağı DƏRHAL
					// bağla, hamı çıxsın.
					h.endLiveRoom(client.RoomID, "host_ended")
				} else {
					// QEYRI-NORMAL qopma (zəif internet / 1006 / ping timeout) VƏ YA
					// cihaz köçürməsi (transferring) → otağı DƏRHAL bağlama.
					// hostGraceWindow gözlə: host (köçürmədə YENİ cihaz) geri qoşulsa
					// (Register) grace ləğv olunur və yayın davam edir; qoşulmasa
					// otaq bağlanır. Zəif internet / cihaz keçidi yayını öldürmür.
					h.scheduleHostGraceEnd(client.RoomID, client.UserID)
				}
			}

		case event := <-h.Broadcast:
			h.handleEvent(event)

		case <-reactionTicker.C:
			h.flushReactions()
		}
	}
}

func (h *LiveHub) flushReactions() {
	h.mu.Lock()
	snapshots := h.reactionBuffer
	h.reactionBuffer = make(map[uint]map[uint]map[string]uint64)
	h.mu.Unlock()

	for roomID, usersReactions := range snapshots {
		h.mu.RLock()
		roomClients, ok := h.rooms[roomID]
		h.mu.RUnlock()

		if !ok {
			continue
		}

		roomTotals := make(map[string]uint64)
		for _, reactions := range usersReactions {
			for name, count := range reactions {
				roomTotals[name] += count
			}
		}

		go func(rID uint, totals map[string]uint64) {
			for reactionName, count := range totals {
				err := database.DB.Exec(`
					INSERT INTO live_room_reactions (live_room_id, reaction_name, count, created_at, updated_at)
					VALUES (?, ?, ?, NOW(), NOW())
					ON CONFLICT (live_room_id, reaction_name)
					DO UPDATE SET count = live_room_reactions.count + EXCLUDED.count, updated_at = NOW()
				`, rID, reactionName, count).Error
				if err != nil {
					log.Printf("💥 Reaction DB upsert hatası: %v", err)
				}
			}
		}(roomID, roomTotals)

		for clientID, client := range roomClients {
			personalizedTotals := make(map[string]uint64)

			for senderID, reactions := range usersReactions {
				if senderID == clientID {
					continue
				}
				for name, count := range reactions {
					personalizedTotals[name] += count
				}
			}

			if len(personalizedTotals) == 0 {
				continue
			}

			eventData, _ := json.Marshal(map[string]interface{}{
				"reactions": personalizedTotals,
			})
			payload, _ := json.Marshal(map[string]interface{}{
				"type":    "reaction_update",
				"room_id": roomID,
				"data":    json.RawMessage(eventData),
			})

			select {
			case client.Send <- payload:
			default:
				client.closeSend()
				go func(c *LiveRoomClient) {
					h.Unregister <- c
				}(client)
			}
		}
	}
}

func (h *LiveHub) handleEvent(event *LiveMessageEvent) {
	h.mu.RLock()
	roomClients, ok := h.rooms[event.RoomID]
	h.mu.RUnlock()

	if !ok {
		return
	}

	// MAFIA: oyun event-ləri ayrı handler-ə yönləndirilir (mafia_flow.go).
	switch event.Type {
	case "mafia_ready", "mafia_night_action", "mafia_vote",
		"mafia_defense_end", "mafia_cancel":
		h.handleMafiaEvent(event)
		return
	}

	// Cihaz köçürməsi: aktiv cihaz "X" ilə kodu bağladı → gözləyən kodu ləğv et
	// (yeni cihaz artıq o kodu istifadə edə bilməsin). Yalnız serverdə silinir;
	// broadcast yoxdur (yerli UI onsuz da bağlandı).
	if event.Type == "live_xfer_cancel" {
		h.CancelXfer(event.SenderID)
		return
	}

	var payload []byte
	if event.Type != "chat_message" && event.Type != "broadcast_request" && event.Type != "reaction" {
		payload, _ = json.Marshal(event)
	}

	switch event.Type {

	case "reaction":
		var dataMap map[string]interface{}
		if err := json.Unmarshal(event.Data, &dataMap); err != nil {
			log.Printf("❌ reaction data parse hatası: %v", err)
			return
		}

		reactionName, ok := dataMap["name"].(string)
		if !ok || reactionName == "" {
			return
		}

		validReactions := map[string]bool{
			"heart": true, "like": true, "laugh": true,
			"withyou": true, "cry": true, "angry": true, "dislike": true,
		}
		if !validReactions[reactionName] {
			return
		}

		// Shadow ban: live_spam istifadəçisinin reaksiyaları
		// agregata yığılmır və başqalarına yayılmır. Sender heç nə
		// hiss etmir — UI öz client-də artıq oynayır.
		h.mu.RLock()
		senderClient, senderExists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if senderExists && senderClient.LiveSpam {
			return
		}

		h.mu.Lock()
		if h.reactionBuffer[event.RoomID] == nil {
			h.reactionBuffer[event.RoomID] = make(map[uint]map[string]uint64)
		}
		if h.reactionBuffer[event.RoomID][event.SenderID] == nil {
			h.reactionBuffer[event.RoomID][event.SenderID] = make(map[string]uint64)
		}
		h.reactionBuffer[event.RoomID][event.SenderID][reactionName]++
		h.mu.Unlock()

	case "live_gift":
		// Canlıda hediyyə göndərmə. Gift göndərmə/coin əməliyyatı client
		// tərəfdən piokio_commerce /gifts/send ilə edilir; bu event YALNIZ
		// real-time yayım üçündür: otaqdakı hər kəs uçan gift animasiyası +
		// chat mesajını görsün. Client göndərir: {receiver_id, gift_id,
		// gift_name, gift_icon_url, quantity, is_anonymous}. Hub sender/receiver
		// adlarını doldurub otağa yayır. Anonim halda sender adı gizlədilir.
		var g struct {
			ReceiverID  uint   `json:"receiver_id"`
			GiftID      uint   `json:"gift_id"`
			GiftName    string `json:"gift_name"`
			GiftIconURL string `json:"gift_icon_url"`
			Quantity    int    `json:"quantity"`
			IsAnonymous bool   `json:"is_anonymous"`
		}
		if err := json.Unmarshal(event.Data, &g); err != nil || g.ReceiverID == 0 {
			return
		}
		if g.Quantity <= 0 {
			g.Quantity = 1
		}

		h.mu.RLock()
		senderClient, senderExists := roomClients[event.SenderID]
		recvClient, recvExists := roomClients[g.ReceiverID]
		h.mu.RUnlock()

		// Shadow-ban: live_spam sender-in gift-i otağa yayılmır.
		if senderExists && senderClient.LiveSpam {
			return
		}

		// Sender adı (anonim isə gizli). senderName = username, yoxsa name.
		senderName := "User"
		var senderAvatar *string
		if senderExists {
			if senderClient.Username != "" {
				senderName = senderClient.Username
			} else if senderClient.Name != "" {
				senderName = senderClient.Name
			}
			senderAvatar = senderClient.Avatar
		}
		if g.IsAnonymous {
			senderName = "Anonymous"
			senderAvatar = nil
		}

		// Receiver adı — otaqdadırsa client cache-dən, yoxsa DB-dən.
		receiverName := "User"
		if recvExists {
			if recvClient.Username != "" {
				receiverName = recvClient.Username
			} else if recvClient.Name != "" {
				receiverName = recvClient.Name
			}
		} else {
			var u struct {
				Name     string
				Username string
			}
			if database.DB.Table("users").Select("name", "username").
				Where("id = ?", g.ReceiverID).Scan(&u).Error == nil {
				if u.Username != "" {
					receiverName = u.Username
				} else if u.Name != "" {
					receiverName = u.Name
				}
			}
		}

		outData, _ := json.Marshal(map[string]interface{}{
			"sender_id":     event.SenderID,
			"sender_name":   senderName,
			"sender_avatar": utils.PrependBaseURL(senderAvatar),
			"receiver_id":   g.ReceiverID,
			"receiver_name": receiverName,
			"gift_id":       g.GiftID,
			"gift_name":     g.GiftName,
			"gift_icon_url": g.GiftIconURL,
			"quantity":      g.Quantity,
			"is_anonymous":  g.IsAnonymous,
		})
		event.Data = outData
		giftPayload, _ := json.Marshal(event)

		for _, client := range roomClients {
			select {
			case client.Send <- giftPayload:
			default:
				client.closeSend()
				go func(c *LiveRoomClient) { h.Unregister <- c }(client)
			}
		}

	case "chat_message":
		var dataMap map[string]interface{}
		if err := json.Unmarshal(event.Data, &dataMap); err != nil {
			log.Printf("❌ chat_message data parse hatası: %v", err)
			return
		}

		textData, _ := dataMap["text"].(string)
		if utils.ContainsBadWord(textData) {
			// göndərənə xəbər ver
			errPayload, _ := json.Marshal(map[string]interface{}{
				"type": "message_blocked",
				"data": map[string]string{
					"reason": "Mesajınız uygunsuz içerik nedeniyle göndərilmədi.",
				},
			})
			h.mu.RLock()
			if sender, ok := roomClients[event.SenderID]; ok {
				select {
				case sender.Send <- errPayload:
				default:
				}
			}
			h.mu.RUnlock()
			return
		}

		gifURL, _ := dataMap["gif_url"].(string)
		imageURL, _ := dataMap["image_url"].(string)
		soundURL, _ := dataMap["sound_url"].(string)

		// sound_id (float64/string) → *uint
		var soundID *uint
		if sv, ok := dataMap["sound_id"]; ok && sv != nil {
			switch v := sv.(type) {
			case float64:
				if v > 0 {
					id := uint(v)
					soundID = &id
				}
			case string:
				if parsed, err := strconv.ParseUint(v, 10, 64); err == nil && parsed > 0 {
					id := uint(parsed)
					soundID = &id
				}
			}
		}

		if textData == "" && gifURL == "" && imageURL == "" && soundURL == "" {
			return
		}

		var replyToID *uint
		if replyVal, exists := dataMap["reply_to_id"]; exists && replyVal != nil {
			switch v := replyVal.(type) {
			case float64:
				if v > 0 {
					id := uint(v)
					replyToID = &id
				}
			case string:
				if parsed, err := strconv.ParseUint(v, 10, 64); err == nil && parsed > 0 {
					id := uint(parsed)
					replyToID = &id
				}
			}
			//log.Printf("🔍 reply_to_id: raw=%v, parsed=%v", replyVal, replyToID)
		}

		h.mu.RLock()
		senderClient, senderExists := roomClients[event.SenderID]
		h.mu.RUnlock()

		senderName := "User"
		var senderAvatar *string
		if senderExists {
			// Chat-də ad yerine username göstərilir (boşdursa ada fallback).
			if senderClient.Username != "" {
				senderName = senderClient.Username
			} else {
				senderName = senderClient.Name
			}
			if senderClient.Avatar != nil {
				avatar := *senderClient.Avatar
				senderAvatar = &avatar
			}
		}

		var replyPreview interface{} = nil
		if replyToID != nil {
			type replyRow struct {
				ID           uint
				Text         string
				SenderID     uint
				SenderName   string
				SenderAvatar *string
			}
			var rr replyRow
			err := database.DB.Table("live_room_messages lm").
				Select("lm.id, lm.text, lm.sender_id, u.username as sender_name, p.profile_image as sender_avatar").
				Joins("LEFT JOIN users u ON u.id = lm.sender_id").
				Joins("LEFT JOIN profiles p ON p.user_id = lm.sender_id").
				Where("lm.id = ?", *replyToID).
				Scan(&rr).Error
			if err == nil && rr.ID != 0 {
				replyPreview = map[string]interface{}{
					"id":          rr.ID,
					"text":        rr.Text,
					"sender_id":   rr.SenderID,
					"sender_name": rr.SenderName,
					"sender_avatar": func() *string {
						if senderExists && senderClient.AvatarType != nil && *senderClient.AvatarType == "gif" {
							return senderAvatar
						}
						return utils.PrependBaseURL(senderAvatar)
					}(),
					"sender_avatar_type": func() *string {
						if senderExists {
							return senderClient.AvatarType
						}
						return nil
					}(),
				}
			}
		}

		// URL-ləri tam et
		var fullImageURL string
		if imageURL != "" {
			if w := utils.PrependS3URL(&imageURL); w != nil {
				fullImageURL = *w
			}
		}
		var fullGifURL string
		if gifURL != "" {
			if w := utils.PrependS3URL(&gifURL); w != nil {
				fullGifURL = *w
			}
		}
		var fullSoundURL string
		if soundURL != "" {
			if w := utils.PrependS3URL(&soundURL); w != nil {
				fullSoundURL = *w
			}
		}

		// DB kayıt
		chatMsg := models.LiveRoomMessage{
			LiveRoomID: event.RoomID,
			SenderID:   event.SenderID,
			Text:       textData,
			ReplyToID:  replyToID,
		}
		if fullImageURL != "" {
			chatMsg.ImageURL = &fullImageURL
		}
		if fullGifURL != "" {
			chatMsg.GifURL = &fullGifURL
		}
		if fullSoundURL != "" {
			chatMsg.SoundURL = &fullSoundURL
		}
		if soundID != nil {
			chatMsg.SoundID = soundID
		}

		if err := database.DB.Create(&chatMsg).Error; err != nil {
			log.Printf("💥 DB KAYIT HATASI: %v", err)
		}

		// DB-dən sonra marshal et — ID artıq doludur
		mentions := utils.ParseMentions(textData)

		updatedData, _ := json.Marshal(map[string]interface{}{
			"id":          chatMsg.ID,
			"text":        textData,
			"gif_url":     fullGifURL,
			"image_url":   fullImageURL,
			"sound_url":   fullSoundURL,
			"sound_id":    soundID,
			"sender_id":   event.SenderID,
			"sender_name": senderName,
			"sender_avatar": func() *string {
				if senderClient.AvatarType != nil && *senderClient.AvatarType == "gif" {
					return senderAvatar
				}
				return utils.PrependBaseURL(senderAvatar)
			}(),
			"sender_avatar_type": func() *string {
				if senderExists {
					return senderClient.AvatarType
				}
				return nil
			}(),
			"reply_to": replyPreview,
			"mentions": mentions,
		})
		event.Data = updatedData

		chatPayload, _ := json.Marshal(event)

		// Anonim yayın: göndərən dinleyici isə mesaj HƏR KƏSƏ Anonym####
		// olaraq gedir (sender_id=0, avatar yox). Göndərənin ÖZÜ isə mesajını
		// real adı ilə görür — ona görə iki fərqli payload hazırlanır.
		// Host/broadcaster göndərəndə heç nə dəyişmir (kimliyi açıqdır).
		anonPayload := chatPayload
		if _, anonName, isAnon := AnonymizeLiveSender(
			event.RoomID, event.SenderID, 0, senderName,
		); isAnon {
			anonData, _ := json.Marshal(map[string]interface{}{
				"id":                 chatMsg.ID,
				"text":               textData,
				"gif_url":            fullGifURL,
				"image_url":          fullImageURL,
				"sound_url":          fullSoundURL,
				"sound_id":           soundID,
				"sender_id":          0,
				"sender_name":        anonName,
				"sender_avatar":      nil,
				"sender_avatar_type": nil,
				"is_anonymous":       true,
				"reply_to":           replyPreview,
				"mentions":           mentions,
			})
			anonEvent := *event
			anonEvent.Data = anonData
			anonPayload, _ = json.Marshal(anonEvent)
		}

		// Shadow ban: əgər sender live_spam-dırsa, mesaj otağa
		// broadcast OLUNMUR. Yalnız sender özünə echo alır ki, mesajın
		// göndərildiyini düşünsün. Heç bir error qaytarılmır.
		senderIsSpam := senderExists && senderClient.LiveSpam

		for _, client := range roomClients {
			if senderIsSpam && client.UserID != event.SenderID {
				continue
			}
			payload := chatPayload
			if client.UserID != event.SenderID {
				if models.IsBlocked(database.DB, event.SenderID, client.UserID) {
					continue
				}
				// Başqalarına anonimləşdirilmiş nüsxə gedir (anonim deyilsə
				// anonPayload elə chatPayload-dur).
				payload = anonPayload
			}
			select {
			case client.Send <- payload:
			default:
				client.closeSend()
				go func(c *LiveRoomClient) { h.Unregister <- c }(client)
			}
		}

	case "broadcast_request":
		h.mu.RLock()
		senderClient, senderExists := roomClients[event.SenderID]
		h.mu.RUnlock()

		// Shadow ban: live_spam istifadəçisinin live-ə qoşulma /
		// danışma istəyi HEÇ KİMƏ göndərilmir (host da daxil olmaqla).
		// Sender-ə də heç bir cavab dönmür — sanki istək çıxıb gedib.
		if senderExists && senderClient.LiveSpam {
			return
		}

		// MAFIA: oyun davam edərkən kimsə yayıma qoşula bilməz. Host-a
		// təklif GETMİR; istəyən adama "oyun davam edir" bildirişi gedir.
		if game, ok := loadGame(event.RoomID); ok && game.Phase != MafiaPhaseEnded {
			denyData, _ := json.Marshal(map[string]interface{}{
				"reason": "Hazırda mafia oyunu davam edir, qoşula bilməzsiniz.",
				"code":   "MAFIA_IN_PROGRESS",
			})
			denyPayload, _ := json.Marshal(map[string]interface{}{
				"type":    "broadcast_request_denied",
				"room_id": event.RoomID,
				"data":    json.RawMessage(denyData),
			})
			if senderExists {
				select {
				case senderClient.Send <- denyPayload:
				default:
				}
			}
			return
		}

		senderName := "User"
		var senderAvatar *string = nil

		if senderExists {
			// Chat-də ad yerine username göstərilir (boşdursa ada fallback).
			if senderClient.Username != "" {
				senderName = senderClient.Username
			} else {
				senderName = senderClient.Name
			}
			if senderClient.Avatar != nil {
				avatar := *senderClient.Avatar
				senderAvatar = &avatar
			}
		}

		updatedData, _ := json.Marshal(map[string]interface{}{
			"sender_id":     event.SenderID,
			"sender_name":   senderName,
			"sender_avatar": utils.PrependBaseURL(senderAvatar),
		})
		event.Data = updatedData

		requestPayload, _ := json.Marshal(event)

		for _, client := range roomClients {
			if client.Role == "host" {
				select {
				case client.Send <- requestPayload:
				default:
					client.closeSend()
					go func(c *LiveRoomClient) {
						h.Unregister <- c
					}(client)
				}
			}
		}

	// Ekran kaydı / screenshot raporu. Otaqdaki HER client öz cihazının
	// ekran-yakalama durumunu (recording başladı/bitti, screenshot alındı)
	// buraya gönderir. Server bunu YALNIZ host + admin client-lere iletir;
	// raporu gönderen kullanıcı (ve diğer izleyiciler) BUNU GÖRMEZ — yani
	// karşı tarafa rapor gittiğini bilmez (gizli moderasyon sinyali).
	//
	// data (client'tan): {"recording": bool, "kind": "recording"|"screenshot"}
	// Çıkış (host/admin'e): yukarıdakilere ek olarak güvenli alanlar —
	//   user_id   : raporu gönderenin id'si (event.SenderID)
	//   user_name : sunucu tarafındaki gerçek username (spoof edilemez)
	// Böylece admin "hangi kullanıcı kayıt alıyor" bilgisini güvenle görür.
	case "screen_recording_status":
		h.mu.RLock()
		srSender, srExists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !srExists {
			return
		}

		// Ghost / shadow-ban kullanıcılar moderasyon sinyali üretmez —
		// otaqda görünmez olmaları gereken kullanıcıların admin'e sızması
		// tutarsız olur. Sessizce yok say.
		if srSender.IsGhost || srSender.LiveSpam {
			return
		}

		var srData map[string]interface{}
		if err := json.Unmarshal(event.Data, &srData); err != nil {
			log.Printf("❌ screen_recording_status data parse hatası: %v", err)
			return
		}
		recording, _ := srData["recording"].(bool)
		kind, _ := srData["kind"].(string)
		if kind != "recording" && kind != "screenshot" {
			kind = "recording"
		}

		srPayload, _ := json.Marshal(map[string]interface{}{
			"type":    "screen_recording_status",
			"room_id": event.RoomID,
			"data": map[string]interface{}{
				"user_id":   event.SenderID,
				"user_name": srSender.Name,
				"recording": recording,
				"kind":      kind,
			},
		})

		for _, client := range roomClients {
			// Sadece host + admin alır. Raporu gönderenin KENDİSİNE
			// göndermeyiz: admin kendi ekranını kaydederse kendi ekranında
			// "kendini ihbar" rozeti çıkmasın (client tarafı da ayrıca
			// kendi user_id'sini filtreler — çift güvence).
			if client.UserID == event.SenderID {
				continue
			}
			if client.Role == "host" || client.IsAdmin {
				select {
				case client.Send <- srPayload:
				default:
					client.closeSend()
					go func(c *LiveRoomClient) {
						h.Unregister <- c
					}(client)
				}
			}
		}

	case "ping":
		h.mu.RLock()
		client, exists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if exists {
			pong, _ := json.Marshal(map[string]string{"type": "pong"})
			select {
			case client.Send <- pong:
			default:
			}
		}

	// viewers_list — istəyən client-ə HAL-HAZIRDA qoşulu olan görünən
	// iştirakçıların (ghost / shadow-ban xaric) siyahısını qaytarır. Sayğac
	// (`viewer_count_update`) ilə EYNİ mənbədən (bağlı WS client-ləri) gəldiyi
	// üçün izləyici pill-i və siyahı həmişə üst-üstə düşür; istəyən özünü də görür.
	// Anonim yayında səhnədə olmayanlar (staff deyilsə) alias ilə göstərilir.
	case "viewers_list":
		h.mu.RLock()
		requester, exists := roomClients[event.SenderID]
		viewers := make([]map[string]interface{}, 0, len(roomClients))
		for _, c := range roomClients {
			if c.IsGhost || c.LiveSpam {
				continue
			}
			uid, name, isAnon := AnonymizeLiveSender(event.RoomID, c.UserID, event.SenderID, firstNonEmpty(c.Username, c.Name))
			var avatar *string
			if !isAnon {
				if c.AvatarType != nil && *c.AvatarType == "gif" {
					avatar = c.Avatar
				} else {
					avatar = utils.PrependBaseURL(c.Avatar)
				}
			}
			viewers = append(viewers, map[string]interface{}{
				"user_id":      uid,
				"user_name":    name,
				"username":     name,
				"user_avatar":  avatar,
				"role":         c.Role,
				"is_anonymous": isAnon,
			})
		}
		h.mu.RUnlock()
		if exists {
			listData, _ := json.Marshal(map[string]interface{}{
				"count":   len(viewers),
				"viewers": viewers,
			})
			listPayload, _ := json.Marshal(map[string]interface{}{
				"type":    "viewers_list",
				"room_id": event.RoomID,
				"data":    json.RawMessage(listData),
			})
			select {
			case requester.Send <- listPayload:
			default:
			}
		}

	case "viewer_count_update":
		for _, client := range roomClients {
			select {
			case client.Send <- payload:
			default:
				client.closeSend()
				go func(c *LiveRoomClient) {
					h.Unregister <- c
				}(client)
			}
		}

	case "question":
		// Host tarafindan tetiklenen icebreaker sorusu — otaqdaki hər kəsə eyni anda göstərilir
		for _, client := range roomClients {
			select {
			case client.Send <- payload:
			default:
				client.closeSend()
				go func(c *LiveRoomClient) {
					h.Unregister <- c
				}(client)
			}
		}

	case "question_vote_update":
		// Ok-Nok səs sayğacı — otaqdakı hər kəsə canlı yayılır
		for _, client := range roomClients {
			select {
			case client.Send <- payload:
			default:
				client.closeSend()
				go func(c *LiveRoomClient) {
					h.Unregister <- c
				}(client)
			}
		}

	case "request_approved":
		var dataMap map[string]interface{}
		if err := json.Unmarshal(event.Data, &dataMap); err != nil {
			log.Printf("❌ request_approved data parse hatası: %v", err)
			return
		}

		targetUserIDFloat, ok := dataMap["target_user_id"].(float64)
		if !ok {
			return
		}

		targetUserID := uint(targetUserIDFloat)
		if targetClient, exists := roomClients[targetUserID]; exists {
			targetClient.Role = "broadcaster"
			// Anonim yayında sahnəyə çıxan kimi kimliyi açılmalıdır.
			InvalidateLiveAnonCache(event.RoomID)
			select {
			case targetClient.Send <- payload:
			default:
				targetClient.closeSend()
				go func(c *LiveRoomClient) {
					h.Unregister <- c
				}(targetClient)
			}
		}

	case "kick_speaker":
		h.mu.RLock()
		ksSender, ksExists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !ksExists || !ksSender.canModerate() {
			return
		}

		var dataMap map[string]interface{}
		if err := json.Unmarshal(event.Data, &dataMap); err != nil {
			log.Printf("❌ kick_speaker data parse hatası: %v", err)
			return
		}

		// Anonim yayinda dinleyicinin user_id'si 0 gelir; o zaman istemci
		// `target_alias` gonderir ve hedef sunucuda cozulur (host kimi
		// attigini ogrenmez).
		h.mu.RLock()
		ksCandidates := make([]uint, 0, len(roomClients))
		for id := range roomClients {
			ksCandidates = append(ksCandidates, id)
		}
		h.mu.RUnlock()

		targetUserID := ResolveKickTarget(event.RoomID, dataMap, ksCandidates)
		if targetUserID == 0 {
			return
		}

		if targetClient, exists := roomClients[targetUserID]; exists {
			targetClient.Role = "audience"
			// Sahnədən düşdü — anonim yayında yenidən gizlənir.
			InvalidateLiveAnonCache(event.RoomID)
			select {
			case targetClient.Send <- payload:
			default:
				targetClient.closeSend()
				go func(c *LiveRoomClient) {
					h.Unregister <- c
				}(targetClient)
			}
		}

	case "game_spin":
		h.mu.RLock()
		sender, exists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !exists || !sender.canModerate() {
			return
		}

		h.mu.RLock()
		var eligible []map[string]interface{}
		for _, c := range roomClients {
			if c.Role == "host" || c.Role == "broadcaster" {
				eligible = append(eligible, map[string]interface{}{
					"user_id": c.UserID,
					"name":    c.Name,
					"avatar": func() *string {
						if c.AvatarType != nil && *c.AvatarType == "gif" {
							return c.Avatar
						}
						return utils.PrependBaseURL(c.Avatar)
					}(),
					"avatar_type": c.AvatarType,
					"role":        c.Role,
				})
			}
		}
		h.mu.RUnlock()

		if len(eligible) == 0 {
			return
		}

		// user_id'ye göre sırala — tüm cihazlarda aynı pozisyon
		sort.Slice(eligible, func(i, j int) bool {
			iID := eligible[i]["user_id"].(uint)
			jID := eligible[j]["user_id"].(uint)
			return iID < jID
		})

		selected := eligible[time.Now().UnixNano()%int64(len(eligible))]
		durationMs := 5000 + int(time.Now().UnixNano()%4000)
		targetAngle := float64(durationMs) * 0.8

		gameState := map[string]interface{}{
			"type": "bottle",
			"state": map[string]interface{}{
				"selected_user":   selected,
				"target_angle":    targetAngle,
				"duration_ms":     durationMs,
				"ordered_players": eligible,
			},
			"started_at": time.Now().UTC(),
		}
		gameStateJSON, _ := json.Marshal(gameState)

		database.DB.Exec(
			"UPDATE live_rooms SET active_game = ? WHERE id = ?",
			string(gameStateJSON), event.RoomID,
		)

		resultData, _ := json.Marshal(map[string]interface{}{
			"type":  "bottle",
			"state": gameState["state"],
		})

		spinPayload, _ := json.Marshal(map[string]interface{}{
			"type":    "game_spin_result",
			"room_id": event.RoomID,
			"data":    json.RawMessage(resultData),
		})

		h.mu.RLock()
		for _, c := range roomClients {
			select {
			case c.Send <- spinPayload:
			default:
			}
		}
		h.mu.RUnlock()

	case "game_stop":
		h.mu.RLock()
		sender, exists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !exists || !sender.canModerate() {
			return
		}

		database.DB.Exec("UPDATE live_rooms SET active_game = NULL WHERE id = ?", event.RoomID)

		stopPayload, _ := json.Marshal(map[string]interface{}{
			"type":    "game_stopped",
			"room_id": event.RoomID,
			"data":    map[string]interface{}{},
		})

		h.mu.RLock()
		for _, c := range roomClients {
			select {
			case c.Send <- stopPayload:
			default:
			}
		}
		h.mu.RUnlock()

	// HOST canlı otaqdakı chat-i hər kəs üçün təmizləyir.
	// Yalnız host icazəlidir. Mesajlar DB-dən SİLİNMİR — yalnız
	// live_rooms.chat_cleared_at = NOW() yazılır. Tarixçə endpoint-i
	// bu vaxtdan sonrakı mesajları qaytarır, ona görə pull-to-refresh
	// edənlər də boş chat görür, data isə DB-də qalır.
	case "clear_chat":
		h.mu.RLock()
		sender, exists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !exists || !sender.canModerate() {
			return
		}

		// Soft-clear: kəsmə nöqtəsini qeyd et (DELETE yox).
		go database.DB.Exec(
			"UPDATE live_rooms SET chat_cleared_at = NOW() WHERE id = ?",
			event.RoomID,
		)

		clearPayload, _ := json.Marshal(map[string]interface{}{
			"type":    "chat_cleared",
			"room_id": event.RoomID,
			"data": map[string]interface{}{
				"cleared_by": event.SenderID,
			},
		})

		h.mu.RLock()
		for _, c := range roomClients {
			select {
			case c.Send <- clearPayload:
			default:
			}
		}
		h.mu.RUnlock()

	// Speaker özünü mute edib/açıb. Otaqdakı hər kəsə yaymaq lazımdır
	// ki, onlar da o iştirakçının avatarında self-mute badge-i görsünlər.
	// Host icazəsindən fərqlidir — burada yalnız özünü mute etmə.
	case "self_mute_change":
		var dataMap map[string]interface{}
		if err := json.Unmarshal(event.Data, &dataMap); err != nil {
			log.Printf("❌ self_mute_change data parse hatası: %v", err)
			return
		}
		isMuted, _ := dataMap["is_muted"].(bool)

		mutePayload, _ := json.Marshal(map[string]interface{}{
			"type":    "self_mute_change",
			"room_id": event.RoomID,
			"data": map[string]interface{}{
				"user_id":  event.SenderID,
				"is_muted": isMuted,
			},
		})

		h.mu.RLock()
		for _, c := range roomClients {
			// Göndərənə də göndərmək lazım deyil — onun lokal UI-i
			// onsuz da güncəllidir. Amma göndərmək ziyan da vermir,
			// idempotent: lokal state ilə eyni olacaq.
			select {
			case c.Send <- mutePayload:
			default:
			}
		}
		h.mu.RUnlock()

	// Push-to-talk (anlıq mikrofon): audience istifadəçi mic düyməsini
	// basıb-tutanda `active:true`, buraxanda `active:false` göndərir.
	// Server bunu sadəcə bütün iştirakçılara ötürür — digər client-lər
	// bu istifadəçini grid-ə qoymur, yalnız səsini eşidir. Rol DƏYİŞMİR.
	case "ptt_change":
		var pttData map[string]interface{}
		if err := json.Unmarshal(event.Data, &pttData); err != nil {
			log.Printf("❌ ptt_change data parse hatası: %v", err)
			return
		}
		pttActive, _ := pttData["active"].(bool)

		// Shadow ban: live_spam istifadəçisinin PTT-si başqalarına yayılmasın.
		h.mu.RLock()
		pttSender, pttSenderExists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if pttSenderExists && pttSender.LiveSpam {
			return
		}

		pttPayload, _ := json.Marshal(map[string]interface{}{
			"type":    "ptt_change",
			"room_id": event.RoomID,
			"data": map[string]interface{}{
				"user_id": event.SenderID,
				"active":  pttActive,
			},
		})

		h.mu.RLock()
		for _, c := range roomClients {
			select {
			case c.Send <- pttPayload:
			default:
			}
		}
		h.mu.RUnlock()

	case "transfer_host":
		h.mu.RLock()
		sender, exists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !exists || !sender.canModerate() {
			return
		}

		var dataMap map[string]interface{}
		if err := json.Unmarshal(event.Data, &dataMap); err != nil {
			return
		}
		targetUserIDFloat, ok := dataMap["target_user_id"].(float64)
		if !ok {
			return
		}
		targetUserID := uint(targetUserIDFloat)

		// Köçürməni edən əsl host idisə öz rolunu broadcaster-ə endirir
		// (otaq tək host-ludur). Admin (host olmayan) başqasını host
		// təyin edəndə isə öz rolu DƏYİŞMİR — o, host deyildi, sadəcə
		// moderator idi və moderator qalır.
		senderWasHost := sender.Role == "host"

		h.mu.Lock()
		if targetClient, exists := roomClients[targetUserID]; exists {
			targetClient.Role = "host"
			InvalidateLiveAnonCache(event.RoomID)
			if senderWasHost {
				sender.Role = "broadcaster" // ← audience deyil
			}
		}
		h.mu.Unlock()

		go database.DB.Exec(
			"UPDATE live_rooms SET host_user_id = ? WHERE id = ?",
			targetUserID, event.RoomID,
		)
		go database.DB.Exec(
			"UPDATE live_room_participants SET role = 'host' WHERE live_room_id = ? AND user_id = ?",
			event.RoomID, targetUserID,
		)
		if senderWasHost {
			go database.DB.Exec(
				"UPDATE live_room_participants SET role = 'broadcaster' WHERE live_room_id = ? AND user_id = ?", // ← audience deyil
				event.RoomID, event.SenderID,
			)
		}

		hasBlocked := models.IsBlocked(database.DB, targetUserID, event.SenderID)
		transferPayload, _ := json.Marshal(map[string]interface{}{
			"type":    "host_transferred",
			"room_id": event.RoomID,
			"data": map[string]interface{}{
				"new_host_id": targetUserID,
				"old_host_id": event.SenderID,
				"has_blocked": hasBlocked,
			},
		})

		h.mu.RLock()
		for _, c := range roomClients {
			select {
			case c.Send <- transferPayload:
			default:
			}
		}
		h.mu.RUnlock()

	case "global_mute_user":
		h.mu.RLock()
		sender, ok := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !ok || !sender.canModerate() {
			return
		}

		var d map[string]interface{}
		if err := json.Unmarshal(event.Data, &d); err != nil {
			return
		}
		targetID := uint(d["target_user_id"].(float64))

		payload, _ := json.Marshal(map[string]interface{}{
			"type":    "user_global_muted",
			"room_id": event.RoomID,
			"data":    map[string]interface{}{"target_user_id": targetID},
		})
		h.mu.RLock()
		for _, c := range roomClients {
			select {
			case c.Send <- payload:
			default:
			}
		}
		h.mu.RUnlock()

	// Host bir istifadəçinin global-mute-unu açır. Hədəf otağa "user_global_unmuted"
	// alır və öz tərəfində mikrofonunu yenidən aktiv edir. Hostdan başqa kimsə
	// bu əməliyyatı edə bilməz. (Filament admin endpoint-i `/internal/live-rooms/
	// :room_id/unmute/:user_id` da paralel olaraq mövcuddur — burası real-time
	// WS yoludur.)
	case "global_unmute_user":
		h.mu.RLock()
		sender, ok := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !ok || !sender.canModerate() {
			return
		}

		var d map[string]interface{}
		if err := json.Unmarshal(event.Data, &d); err != nil {
			return
		}
		targetID := uint(d["target_user_id"].(float64))

		payload, _ := json.Marshal(map[string]interface{}{
			"type":    "user_global_unmuted",
			"room_id": event.RoomID,
			"data":    map[string]interface{}{"target_user_id": targetID},
		})
		h.mu.RLock()
		for _, c := range roomClients {
			select {
			case c.Send <- payload:
			default:
			}
		}
		h.mu.RUnlock()

	case "kick_from_live":
		h.mu.RLock()
		sender, senderExists := roomClients[event.SenderID]
		h.mu.RUnlock()
		if !senderExists || !sender.canModerate() {
			return
		}

		var d map[string]interface{}
		if err := json.Unmarshal(event.Data, &d); err != nil {
			return
		}
		// Anonim yayin: user_id 0 gelirse `target_alias` uzerinden coz.
		h.mu.RLock()
		kflCandidates := make([]uint, 0, len(roomClients))
		for id := range roomClients {
			kflCandidates = append(kflCandidates, id)
		}
		h.mu.RUnlock()

		targetID := ResolveKickTarget(event.RoomID, d, kflCandidates)
		if targetID == 0 {
			return
		}

		h.mu.RLock()
		tClient, tExists := roomClients[targetID]
		h.mu.RUnlock()
		if !tExists {
			return
		}

		go func() {
			if err := database.DB.Exec(`
				INSERT INTO live_room_bans (live_room_id, user_id, created_at)
				VALUES (?, ?, NOW())
				ON CONFLICT (live_room_id, user_id) DO NOTHING
			`, event.RoomID, targetID).Error; err != nil {
				log.Printf("❌ live_room_bans insert hatası: %v", err)
			}
		}()

		// Anonim yayinda gercek id'yi YAYINLAMA — yoksa atilan anonim
		// dinleyicinin kimligi tum odaya sizardi. Atilan kisinin KENDISI
		// gercek id'yi alir (kendi ekranini kapatabilsin diye); digerlerine
		// alias gider.
		anonRoom := isLiveRoomAnonymous(event.RoomID)

		realPayload, _ := json.Marshal(map[string]interface{}{
			"type":    "kicked_from_live",
			"room_id": event.RoomID,
			"data":    map[string]interface{}{"target_user_id": targetID},
		})
		othersPayload := realPayload
		if anonRoom {
			othersPayload, _ = json.Marshal(map[string]interface{}{
				"type":    "kicked_from_live",
				"room_id": event.RoomID,
				"data": map[string]interface{}{
					"target_user_id": 0,
					"target_alias":   BuildLiveAnonAlias(event.RoomID, targetID),
				},
			})
		}

		// Issue 23: alıcılar kilid altında SNAPSHOT edilir, kanal yazıları
		// kilid buraxıldıqdan SONRA (bax liveRoomSnapshot).
		for _, c := range h.liveRoomSnapshot(event.RoomID) {
			p := othersPayload
			if c.UserID == targetID {
				p = realPayload
			}
			select {
			case c.Send <- p:
			default:
			}
		}

		go func(c *LiveRoomClient) { h.Unregister <- c }(tClient)

	case "trigger_block_kick":
		var dataMap map[string]interface{}
		if err := json.Unmarshal(event.Data, &dataMap); err != nil {
			log.Printf("❌ trigger_block_kick data parse hatası: %v", err)
			return
		}

		targetUserIDFloat, ok := dataMap["target_user_id"].(float64)
		if !ok {
			return
		}

		h.EnforceBlock(event.SenderID, uint(targetUserIDFloat))
	}
}

func (h *LiveHub) EnforceBlock(blockerID, blockedID uint) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, clients := range h.rooms {
		if _, blockerExists := clients[blockerID]; blockerExists {
			if blockedClient, blockedExists := clients[blockedID]; blockedExists {
				kickEvent, _ := json.Marshal(map[string]interface{}{
					"type": "kicked_by_block",
					"data": map[string]string{
						"message": "Bu yayından kənarlaşdırıldınız.",
					},
				})

				select {
				case blockedClient.Send <- kickEvent:
				default:
				}

				go func(c *LiveRoomClient) {
					h.Unregister <- c
				}(blockedClient)
			}
		}
	}
}

func (h *LiveHub) ForceEndRoom(c *gin.Context) {
	roomIDStr := c.Param("room_id")
	roomID, err := strconv.ParseUint(roomIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid room_id"})
		return
	}

	// Admin/host QƏTİ bağlama: pending grace-i ləğv et, status=ended (idempotent —
	// Laravel çağıran tərəf də yazır) və otaqdakı hamıya `ended` (forced) yayımla.
	h.endLiveRoom(uint(roomID), "admin_ended")

	c.JSON(http.StatusOK, gin.H{"message": "Room force ended."})
}

// ClearChat — Filament admin paneldən çağrılır.
// Canlı otaqdakı chat-i hər kəs üçün təmizləyir.
// Host-un WS üzərindən göndərdiyi "clear_chat" event-i ilə eyni nəticə:
// mesajlar DB-dən SİLİNMİR — yalnız live_rooms.chat_cleared_at = NOW()
// yazılır və otağa "chat_cleared" yayılır. Client-lər yerli state-lərini
// sıfırlayır, tarixçə endpoint-i isə bu vaxtdan sonrakı mesajları qaytarır.
func (h *LiveHub) ClearChat(c *gin.Context) {
	roomIDStr := c.Param("room_id")
	roomID, err := strconv.ParseUint(roomIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid room_id"})
		return
	}

	// Soft-clear: kəsmə nöqtəsini qeyd et (DELETE yox). Sinxron icra
	// edirik ki, cavab qaytarmadan əvvəl DB həqiqətən yenilənsin.
	if err := database.DB.Exec(
		"UPDATE live_rooms SET chat_cleared_at = NOW() WHERE id = ?",
		uint(roomID),
	).Error; err != nil {
		log.Printf("❌ ClearChat DB yeniləmə xətası (room %d): %v", roomID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to clear chat"})
		return
	}

	clearPayload, _ := json.Marshal(map[string]interface{}{
		"type":    "chat_cleared",
		"room_id": uint(roomID),
		"data": map[string]interface{}{
			"cleared_by": 0, // 0 = admin/Filament (host SenderID deyil)
		},
	})

	// Issue 23: snapshot kilid altında, göndərmə kiliddən KƏNARDA.
	for _, client := range h.liveRoomSnapshot(uint(roomID)) {
		select {
		case client.Send <- clearPayload:
		default:
		}
	}

	c.JSON(http.StatusOK, gin.H{"message": "Live room chat cleared."})
}

// KickUser — Filament admin paneldən çağrılır.
// İstifadəçini canlı otaqdan çıxarır və bütün otağa "kicked_from_live" yayır.
func (h *LiveHub) KickUser(c *gin.Context) {
	roomIDStr := c.Param("room_id")
	roomID, err := strconv.ParseUint(roomIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid room_id"})
		return
	}

	userIDStr := c.Param("user_id")
	userID, err := strconv.ParseUint(userIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user_id"})
		return
	}

	payload, _ := json.Marshal(map[string]interface{}{
		"type":    "kicked_from_live",
		"room_id": uint(roomID),
		"data":    map[string]interface{}{"target_user_id": uint(userID)},
	})

	// Issue 23: snapshot kilid altında, göndərmə kiliddən KƏNARDA.
	var targetClient *LiveRoomClient
	for _, client := range h.liveRoomSnapshot(uint(roomID)) {
		if client.UserID == uint(userID) {
			targetClient = client
		}
		select {
		case client.Send <- payload:
		default:
		}
	}

	if targetClient != nil {
		go func(c *LiveRoomClient) { h.Unregister <- c }(targetClient)
	}

	c.JSON(http.StatusOK, gin.H{"message": "User kicked from live room."})
}

// SetLiveSpam — Filament admin paneldən çağrılır.
// İstifadəçinin shadow ban (live_spam) statusunu BÜTÜN aktiv canlı
// otaqlardakı açıq client obyektlərində REAL-TIME yeniləyir.
//
// Problem: HandleWebSocket live_spam dəyərini yalnız WS bağlantısı
// qurulan an bir dəfə oxuyub client obyektinə "dondurur". İstifadəçi
// otaqda ikən admin onu live_spam = true etsə, yaddaşdakı client
// obyekti köhnə (false) dəyəri saxladığı üçün shadow ban yalnız
// reconnect-dən sonra işə düşürdü. Bu handler həmin boşluğu bağlayır.
//
// live_spam = true olduqda: əgər user əvvəl görünən idisə, otağa onun
// "ayrıldığı" effektini veririk — viewer count azalır və user_left
// yayılır ki, qalan iştirakçılar üçün də görünməz olsun.
// live_spam = false olduqda: əksinə, user "qoşulmuş" kimi yenidən
// görünür — viewer count artır və user_joined yayılır.
//
// Qeyd: Filament users.live_spam sütununu DB-də onsuz da yeniləyir;
// bu endpoint yalnız yaddaşdakı canlı vəziyyəti sinxronlaşdırır.
func (h *LiveHub) SetLiveSpam(c *gin.Context) {
	userIDStr := c.Param("user_id")
	userID, err := strconv.ParseUint(userIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user_id"})
		return
	}

	// Body: {"live_spam": true}  — yoxdursa true qəbul edirik.
	var body struct {
		LiveSpam *bool `json:"live_spam"`
	}
	_ = c.ShouldBindJSON(&body)
	newVal := true
	if body.LiveSpam != nil {
		newVal = *body.LiveSpam
	}

	type affectedRoom struct {
		roomID   uint
		count    int
		wasGhost bool
		userName string
	}
	var affected []affectedRoom

	h.mu.Lock()
	for roomID, clients := range h.rooms {
		client, exists := clients[uint(userID)]
		if !exists {
			continue
		}
		// Real dəyişiklik yoxdursa keç.
		if client.LiveSpam == newVal {
			continue
		}
		client.LiveSpam = newVal

		ar := affectedRoom{
			roomID:   roomID,
			wasGhost: client.IsGhost,
			userName: client.Name,
		}
		// Yeni dəyər tətbiq olunduqdan sonra görünən izləyici sayı.
		ar.count = h.visibleCount(roomID)
		affected = append(affected, ar)
	}
	h.mu.Unlock()

	// Ghost user üçün heç bir görünürlük eventi yaymırıq — o, live_spam
	// statusundan asılı olmayaraq onsuz da daimi görünməzdir.
	for _, ar := range affected {
		if ar.wasGhost {
			continue
		}

		h.mu.RLock()
		roomClients, ok := h.rooms[ar.roomID]
		h.mu.RUnlock()
		if !ok {
			continue
		}

		// Viewer count yenilənməsi — hər iki istiqamətdə.
		countData, _ := json.Marshal(map[string]interface{}{"count": ar.count})
		countPayload, _ := json.Marshal(map[string]interface{}{
			"type":    "viewer_count_update",
			"room_id": ar.roomID,
			"data":    json.RawMessage(countData),
		})

		var visibilityPayload []byte
		if newVal {
			// Artıq shadow-ban: user otaqda qalanlar üçün "ayrıldı".
			d, _ := json.Marshal(map[string]interface{}{
				"user_id": uint(userID),
			})
			visibilityPayload, _ = json.Marshal(map[string]interface{}{
				"type":    "user_left",
				"room_id": ar.roomID,
				"data":    json.RawMessage(d),
			})
		} else {
			// Shadow-ban götürüldü: user yenidən "qoşuldu".
			// Anonim yayında bu bildiriş də kimliyi açmamalıdır.
			joinUserID := uint(userID)
			joinName := ar.userName
			if _, anonName, isAnon := AnonymizeLiveSender(
				ar.roomID, uint(userID), 0, ar.userName,
			); isAnon {
				joinUserID = 0
				joinName = anonName
			}
			d, _ := json.Marshal(map[string]interface{}{
				"user_id":   joinUserID,
				"user_name": joinName,
			})
			visibilityPayload, _ = json.Marshal(map[string]interface{}{
				"type":    "user_joined",
				"room_id": ar.roomID,
				"data":    json.RawMessage(d),
			})
		}

		for cid, client := range roomClients {
			// Hədəf user-in özünə görünürlük eventi göndərmirik —
			// o, banlandığını/açıldığını hiss etməməlidir (silent).
			if cid == uint(userID) {
				continue
			}
			select {
			case client.Send <- countPayload:
			default:
			}
			select {
			case client.Send <- visibilityPayload:
			default:
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"message":        "Live spam status synced.",
		"user_id":        uint(userID),
		"live_spam":      newVal,
		"rooms_affected": len(affected),
	})
}

// UnmuteUser — Filament admin paneldən çağrılır.
// İstifadəçinin sesini admin tərəfindən geri açır.
func (h *LiveHub) UnmuteUser(c *gin.Context) {
	roomIDStr := c.Param("room_id")
	roomID, err := strconv.ParseUint(roomIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid room_id"})
		return
	}

	userIDStr := c.Param("user_id")
	userID, err := strconv.ParseUint(userIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user_id"})
		return
	}

	payload, _ := json.Marshal(map[string]interface{}{
		"type":    "user_global_unmuted",
		"room_id": uint(roomID),
		"data":    map[string]interface{}{"target_user_id": uint(userID)},
	})

	// Issue 23: snapshot kilid altında, göndərmə kiliddən KƏNARDA.
	for _, client := range h.liveRoomSnapshot(uint(roomID)) {
		select {
		case client.Send <- payload:
		default:
		}
	}

	c.JSON(http.StatusOK, gin.H{"message": "User unmuted in live room."})
}

// MuteUser — Filament admin paneldən çağrılır.
// İstifadəçini bu otaq üçün susturur. Yalnız admin Filament üzərindən geri aça bilər.
func (h *LiveHub) MuteUser(c *gin.Context) {
	roomIDStr := c.Param("room_id")
	roomID, err := strconv.ParseUint(roomIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid room_id"})
		return
	}

	userIDStr := c.Param("user_id")
	userID, err := strconv.ParseUint(userIDStr, 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user_id"})
		return
	}

	payload, _ := json.Marshal(map[string]interface{}{
		"type":    "user_global_muted",
		"room_id": uint(roomID),
		"data":    map[string]interface{}{"target_user_id": uint(userID)},
	})

	// Issue 23: snapshot kilid altında, göndərmə kiliddən KƏNARDA.
	for _, client := range h.liveRoomSnapshot(uint(roomID)) {
		select {
		case client.Send <- payload:
		default:
		}
	}

	c.JSON(http.StatusOK, gin.H{"message": "User muted in live room."})
}

// firstNonEmpty — ilk boş olmayan sətri qaytarır (viewers_list ad seçimi).
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
