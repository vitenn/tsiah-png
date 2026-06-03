package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/line/line-bot-sdk-go/v8/linebot"
)

type Restaurant struct {
	Name      string
	DistanceM float64
	Minutes   int
	Lat       float64
	Lng       float64

	GoogleURL string
	Rating    float64
	PhotoURL  string
	Keyword   string // 新增：餐廳備註/關鍵字
}

var bot *linebot.Client
var sessions sync.Map     // map[userID]([]Restaurant)
var userStates sync.Map   // map[userID]string，用來記錄使用者的上下文狀態
var dynamicBaseURL string // 自動記錄目前的 ngrok 網址

// 💡 定義 C++ 核心與 Go 共享的純文字資料庫路徑（已棄用，改為用戶隔離模式）
const dbPath = "restaurants.txt"

// 🔐 用戶隔離相關的全局變數
var userDBMutex sync.Map // map[userID]*sync.Mutex - 每個用戶的文件互斥鎖

var dineMutex sync.Mutex

const dineCountsFile = "dine_counts.json"

var notifyMutex sync.Mutex

const notifyPrefsFile = "notify_prefs.json"

// 🔐 =========================
// 用戶隔離相關的辅助函數
// =========================

// getRestaurantDBPath 根據 userID 生成餐廳數據庫文件路徑
func getRestaurantDBPath(userID string) string {
	return fmt.Sprintf("restaurant_%s.txt", userID)
}

// getUserMutex 獲取或創建該用戶的互斥鎖
func getUserMutex(userID string) *sync.Mutex {
	val, _ := userDBMutex.LoadOrStore(userID, &sync.Mutex{})
	return val.(*sync.Mutex)
}

// readUserRestaurants 讀取該用戶的所有餐廳並解析為 Restaurant 結構
func readUserRestaurants(userID string) ([]Restaurant, error) {
	mutex := getUserMutex(userID)
	mutex.Lock()
	defer mutex.Unlock()

	dbPath := getRestaurantDBPath(userID)
	input, err := os.ReadFile(dbPath)
	if err != nil {
		// 文件不存在時返回空列表（而非錯誤），因為新用戶還沒添加過餐廳
		if os.IsNotExist(err) {
			return []Restaurant{}, nil
		}
		return nil, err
	}

	var result []Restaurant
	dbLines := strings.Split(string(input), "\n")
	extraInfoMap := make(map[string]Restaurant)

	for _, l := range dbLines {
		parts := strings.Split(strings.TrimSpace(l), "|")
		// 格式：名稱|0|0|緯度|經度|Google網址|評分|圖片網址|關鍵字
		if len(parts) >= 5 {
			name := parts[0]
			latF, _ := strconv.ParseFloat(parts[3], 64)
			lngF, _ := strconv.ParseFloat(parts[4], 64)

			res := Restaurant{Name: name, Lat: latF, Lng: lngF}

			if len(parts) >= 6 && parts[5] != "" {
				res.GoogleURL = parts[5]
			}
			if len(parts) >= 7 {
				r, _ := strconv.ParseFloat(parts[6], 64)
				res.Rating = r
			}
			if len(parts) >= 8 && parts[7] != "" {
				res.PhotoURL = parts[7]
			}
			if len(parts) >= 9 && parts[8] != "" {
				res.Keyword = parts[8]
			}

			extraInfoMap[name] = res
			result = append(result, res)
		}
	}

	return result, nil
}

func main() {
	token := os.Getenv("LINE_CHANNEL_ACCESS_TOKEN")
	secret := os.Getenv("LINE_CHANNEL_SECRET")

	if token == "" || secret == "" {
		log.Fatal("LINE_CHANNEL_ACCESS_TOKEN and LINE_CHANNEL_SECRET must be set")
	}

	var err error
	bot, err = linebot.New(secret, token)
	if err != nil {
		log.Fatalf("linebot.New: %v", err)
	}

	http.HandleFunc("/webhook", webhookHandler)
	http.HandleFunc("/my-collection", collectionWebHandler)
	http.HandleFunc("/go-to-maps", goToMapsHandler)
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	go startMealReminder()

	addr := ":" + port
	log.Printf("Listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}

func startMealReminder() {
	// 使用台灣時區
	location := time.FixedZone("CST", 8*3600)
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for t := range ticker.C {
		now := t.In(location)
		currentHM := now.Format("15:04")

		var mealType, mealName string
		switch currentHM {
		case "08:00":
			mealType, mealName = "breakfast", "早餐"
		case "13:00":
			mealType, mealName = "lunch", "午餐"
		case "19:30":
			mealType, mealName = "dinner", "晚餐"
		default:
			continue
		}

		notifyMutex.Lock()
		prefs := make(map[string]map[string]bool)
		if fileBytes, err := os.ReadFile(notifyPrefsFile); err == nil {
			json.Unmarshal(fileBytes, &prefs)
		}
		notifyMutex.Unlock()

		for userID, userPrefs := range prefs {
			// 如果有設定且該餐期為 true，才發送
			if isEnabled, ok := userPrefs[mealType]; ok && isEnabled {
				msg := fmt.Sprintf("大帝溫馨提醒：該吃%s啦！點擊「食肆雷達」或「跋桮」讓大帝為你指點迷津！", mealName)
				if _, err := bot.PushMessage(userID, linebot.NewTextMessage(msg)).Do(); err != nil {
					log.Printf("Meal reminder push failed for %s: %v", userID, err)
				}
			}
		}
	}
}

func webhookHandler(w http.ResponseWriter, r *http.Request) {
	log.Printf("[====== Webhook 觸發了！ =====] 收到來自：%s 的請求", r.RemoteAddr)

	// 自動捕捉 ngrok 的網址，免去手動設定 BASE_URL
	if r.Host != "" {
		dynamicBaseURL = "https://" + r.Host
	}

	// 暫時性偵錯：記錄簽章與 request body 摘要，然後恢復 body 給 ParseRequest 使用
	sig := r.Header.Get("X-Line-Signature")
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		log.Printf("read body error: %v", err)
	} else {
		bstr := string(bodyBytes)
		if len(bstr) > 1000 {
			bstr = bstr[:1000] + "...(truncated)"
		}
		log.Printf("X-Line-Signature=%s, body=%s", sig, bstr)
		if os.Getenv("DEBUG_DUMP_BODY") == "1" {
			if writeErr := os.WriteFile("body.json", bodyBytes, 0644); writeErr != nil {
				log.Printf("write body.json error: %v", writeErr)
			} else {
				log.Printf("wrote debug body to body.json")
			}
			if writeErr := os.WriteFile("body.sig", []byte(sig), 0644); writeErr != nil {
				log.Printf("write body.sig error: %v", writeErr)
			}
			secret := os.Getenv("LINE_CHANNEL_SECRET")
			if secret != "" {
				h := hmac.New(sha256.New, []byte(secret))
				h.Write(bodyBytes)
				expected := base64.StdEncoding.EncodeToString(h.Sum(nil))
				log.Printf("expected signature=%s", expected)
			}
		}
	}
	// restore body for ParseRequest
	r.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

	events, err := bot.ParseRequest(r)
	if err != nil {
		if err == linebot.ErrInvalidSignature {
			log.Printf("ParseRequest error: %v, signature=%s", err, sig)
			http.Error(w, "Invalid signature", http.StatusBadRequest)
			return
		}
		log.Printf("ParseRequest error: %v", err)
		http.Error(w, "Parse error", http.StatusInternalServerError)
		return
	}
	log.Printf("ParseRequest succeeded, events=%d", len(events))

	ctx := r.Context()
	for _, ev := range events {
		if ev.Type == linebot.EventTypeMessage {
			switch msg := ev.Message.(type) {
			case *linebot.LocationMessage:
				go handleLocation(context.Background(), ev.ReplyToken, ev.Source.UserID, msg)
			case *linebot.TextMessage:
				go handleText(ctx, ev.ReplyToken, ev.Source.UserID, msg.Text)
			default:
				// ignore other message types for now
			}
		} else if ev.Type == linebot.EventTypePostback {
			go handlePostback(ctx, ev.ReplyToken, ev.Source.UserID, ev.Postback.Data)
		}
	}

	w.WriteHeader(200)
}

func handleLocation(ctx context.Context, replyToken, userID string, msg *linebot.LocationMessage) {
	// 🌟 1. 執行 C++ 核心程式，計算附近餐廳
	latStr := fmt.Sprintf("%f", msg.Latitude)
	lngStr := fmt.Sprintf("%f", msg.Longitude)
	userDBPath := getRestaurantDBPath(userID) // 取得用戶特定的資料庫檔名
	cmd := exec.CommandContext(ctx, "./engine", latStr, lngStr, userDBPath)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			log.Printf("❌ C++ 核心崩潰原因 (stderr): %s", string(exitErr.Stderr))
		}
		log.Printf("engine error: %v", err)
		_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("計算餐廳時發生錯誤")).Do()
		return
	}

	// 🌟 2. 解析 C++ 回傳的餐廳資料
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var nearby []Restaurant
	for _, line := range lines {
		if line == "NONE" || line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 5 {
			continue
		}
		// 原本解析 C++ parts[0] 到 parts[4] 的部分保留
		name := parts[0]
		distM, _ := strconv.ParseFloat(parts[1], 64)
		minsF, _ := strconv.ParseFloat(parts[2], 64)
		latF, _ := strconv.ParseFloat(parts[3], 64)
		lngF, _ := strconv.ParseFloat(parts[4], 64)

		if distM <= 2000 { // 僅處理 2 公里內的餐廳
			// 組合 C++ 的距離資料
			res := Restaurant{Name: name, DistanceM: distM, Minutes: int(minsF + 0.5), Lat: latF, Lng: lngF}
			nearby = append(nearby, res)
		}
	}

	// 🌟 3. 讀取用戶個人的擴充資料庫
	userRestaurants, _ := readUserRestaurants(userID)
	extraInfoMap := make(map[string]Restaurant)
	for _, res := range userRestaurants {
		extraInfoMap[res.Name] = res
	}

	// 🌟 4. 合併 C++ 資料與擴充資料庫
	for i := range nearby {
		if ext, exists := extraInfoMap[nearby[i].Name]; exists {
			// 如果擴充資料庫中有對應的餐廳，補充資料
			nearby[i].GoogleURL = ext.GoogleURL
			nearby[i].Rating = ext.Rating
			nearby[i].PhotoURL = ext.PhotoURL
			nearby[i].Keyword = ext.Keyword
		} else {
			// 預設防呆圖片
			nearby[i].PhotoURL = "https://images.unsplash.com/photo-1546069901-ba9599a7e63c?w=500"
		}
	}

	// 檢查狀態
	state, ok := userStates.Load(userID)
	isBuaPue := ok && state.(string) == "waiting_for_bua_pue_loc"

	// 收到位置後，不管當初是什麼狀態，都清空它，避免卡住
	userStates.Delete(userID)

	// 🌟 5. 組合 Flex Carousel 傳送 (取代原本的純文字回覆)
	var bubbles []*linebot.BubbleContainer
	for i, r := range nearby {
		if i >= 9 { // 留一個位置給「刪除餐廳」卡片
			break
		}
		bubbles = append(bubbles, createRestaurantBubble(userID, r))
	}

	if len(bubbles) > 0 && !isBuaPue {
		// 加入「刪除餐廳」卡片
		deleteBubble := &linebot.BubbleContainer{
			Type: linebot.FlexContainerTypeBubble,
			Body: &linebot.BoxComponent{
				Type:   linebot.FlexComponentTypeBox,
				Layout: linebot.FlexBoxLayoutTypeVertical,
				Contents: []linebot.FlexComponent{
					&linebot.TextComponent{
						Type:   linebot.FlexComponentTypeText,
						Text:   "看到不想吃的？",
						Weight: linebot.FlexTextWeightTypeBold,
						Size:   linebot.FlexTextSizeTypeLg,
						Align:  linebot.FlexComponentAlignTypeCenter,
					},
					&linebot.TextComponent{
						Type:   linebot.FlexComponentTypeText,
						Text:   "點擊下方按鈕將其從資料庫中移除",
						Size:   linebot.FlexTextSizeTypeSm,
						Color:  "#666666",
						Wrap:   true,
						Align:  linebot.FlexComponentAlignTypeCenter,
						Margin: linebot.FlexComponentMarginTypeMd,
					},
				},
				JustifyContent: linebot.FlexComponentJustifyContentTypeCenter,
				AlignItems:     linebot.FlexComponentAlignItemsTypeCenter,
			},
			Footer: &linebot.BoxComponent{
				Type:    linebot.FlexComponentTypeBox,
				Layout:  linebot.FlexBoxLayoutTypeVertical,
				Spacing: linebot.FlexComponentSpacingTypeSm,
				Contents: []linebot.FlexComponent{
					&linebot.ButtonComponent{
						Type:  linebot.FlexComponentTypeButton,
						Style: linebot.FlexButtonStyleTypePrimary,
						Color: "#db4437",
						Action: &linebot.PostbackAction{
							Label: "刪除餐廳",
							Data:  "action=list_delete_restaurants",
						},
					},
				},
				Flex: linebot.IntPtr(0),
			},
		}
		bubbles = append(bubbles, deleteBubble)

		// 建立 Flex Carousel
		carousel := &linebot.CarouselContainer{
			Type:     linebot.FlexContainerTypeCarousel,
			Contents: bubbles,
		}
		flexMsg := linebot.NewFlexMessage("吾為汝挑選的食肆名單", carousel)

		// 發送 Flex Message
		_, err := bot.ReplyMessage(replyToken, flexMsg).Do()
		if err != nil {
			log.Printf("發送 Flex Message 失敗: %v", err)
		} else {
			log.Println("✨ [食肆雷達] 成功發送精美 Flex Carousel！")
		}
	}

	if len(nearby) == 0 {
		if isBuaPue {
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("笑桮！這附近方圓兩公里內找不到餐廳！點擊「加入餐廳」告訴吾！")).Do()
		} else {
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("找不到 2 公里內的餐廳")).Do()
		}
		return
	}

	sessions.Store(userID, nearby)

	if isBuaPue {
		// 隨機盲抽附近的一家
		randomIndex := rand.Intn(len(nearby))
		chosen := nearby[randomIndex]

		replyMsg := fmt.Sprintf("聖桮！\n今晚就去吃【%s】！\n距離你 %.0f 公尺，走路大約 %d 分鐘就到了！", chosen.Name, chosen.DistanceM, chosen.Minutes)

		baseURL := getBaseURL()
		actionURI := fmt.Sprintf("https://www.google.com/maps/dir/?api=1&destination=%f,%f", chosen.Lat, chosen.Lng)
		finalURI := actionURI
		if baseURL != "" {
			finalURI = fmt.Sprintf("%s/go-to-maps?userId=%s&resName=%s&target=%s", baseURL, userID, url.QueryEscape(chosen.Name), url.QueryEscape(actionURI))
		}

		// 順便附上地圖導航按鈕給他
		bubble := &linebot.BubbleContainer{
			Type: linebot.FlexContainerTypeBubble,
			Body: &linebot.BoxComponent{
				Type:   linebot.FlexComponentTypeBox,
				Layout: linebot.FlexBoxLayoutTypeVertical,
				Contents: []linebot.FlexComponent{
					&linebot.TextComponent{
						Type:   linebot.FlexComponentTypeText,
						Text:   replyMsg,
						Wrap:   true,
						Weight: linebot.FlexTextWeightTypeBold,
					},
				},
			},
			Footer: &linebot.BoxComponent{
				Type:   linebot.FlexComponentTypeBox,
				Layout: linebot.FlexBoxLayoutTypeVertical,
				Contents: []linebot.FlexComponent{
					&linebot.ButtonComponent{
						Type:   linebot.FlexComponentTypeButton,
						Style:  linebot.FlexButtonStyleTypePrimary,
						Color:  "#00b900",
						Action: linebot.NewURIAction("從 Google Maps 打開", finalURI),
					},
				},
			},
		}

		flexMsg := linebot.NewFlexMessage("大帝賜食", bubble)
		_, _ = bot.ReplyMessage(replyToken, flexMsg).Do()
		return
	}

	var b strings.Builder
	for i, r := range nearby {
		fmt.Fprintf(&b, "%d. %s — %.0fm, 約 %d 分鐘\n", i+1, r.Name, r.DistanceM, r.Minutes)
	}
	_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage(b.String())).Do()
}

func handleText(ctx context.Context, replyToken, userID, text string) {
	// 防呆機制：如果使用者點了其他功能，就清空可能卡住的「跋桮」狀態
	if text == "加入餐廳" || text == "食肆雷達" || text == "我的收藏" || text == "通知設定" || strings.Contains(text, "maps.app") {
		// 這裡不直接 Delete，而是用字首判斷是否要覆蓋。如果他點了其他按鈕，才清空。
		// 但如果是輸入網址，也要清空其他狀態。
		userStates.Delete(userID)
	}

	// 檢查是否正在等待輸入關鍵字
	if state, ok := userStates.Load(userID); ok {
		stateStr := state.(string)
		if strings.HasPrefix(stateStr, "waiting_for_keyword|") {
			resName := strings.TrimPrefix(stateStr, "waiting_for_keyword|")

			// 寫入資料庫
			err := updateKeywordInDatabase(userID, resName, text)
			if err != nil {
				log.Printf("更新關鍵字失敗: %v", err)
				_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("儲存關鍵字時發生錯誤，請稍後再試。")).Do()
			} else {
				_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage(fmt.Sprintf("加入成功！已將「%s」的備註設為「%s」", resName, text))).Do()
			}

			// 完成後清空狀態
			userStates.Delete(userID)
			return
		}
	}

	if text == "通知設定" {
		notifyMutex.Lock()
		prefs := make(map[string]map[string]bool)
		if fileBytes, err := os.ReadFile(notifyPrefsFile); err == nil {
			json.Unmarshal(fileBytes, &prefs)
		}
		notifyMutex.Unlock()

		userPrefs := prefs[userID]
		if userPrefs == nil {
			userPrefs = make(map[string]bool)
		}

		// Helper func to gen button text
		getBtnText := func(mealType, mealName string) string {
			if isEnabled, ok := userPrefs[mealType]; ok && isEnabled {
				return "關閉" + mealName + "提醒"
			}
			return "開啟" + mealName + "提醒"
		}
		// Helper func to gen button style/color
		getBtnStyle := func(mealType string) (linebot.FlexButtonStyleType, string) {
			if isEnabled, ok := userPrefs[mealType]; ok && isEnabled {
				return linebot.FlexButtonStyleTypeSecondary, "#e0e0e0"
			}
			return linebot.FlexButtonStyleTypePrimary, "#00b900"
		}

		bStyle, bColor := getBtnStyle("breakfast")
		lStyle, lColor := getBtnStyle("lunch")
		dStyle, dColor := getBtnStyle("dinner")

		bubble := &linebot.BubbleContainer{
			Type: linebot.FlexContainerTypeBubble,
			Body: &linebot.BoxComponent{
				Type:   linebot.FlexComponentTypeBox,
				Layout: linebot.FlexBoxLayoutTypeVertical,
				Contents: []linebot.FlexComponent{
					&linebot.TextComponent{
						Type:   linebot.FlexComponentTypeText,
						Text:   "大帝的食飯提醒設定",
						Weight: linebot.FlexTextWeightTypeBold,
						Size:   linebot.FlexTextSizeTypeLg,
					},
					&linebot.TextComponent{
						Type:   linebot.FlexComponentTypeText,
						Text:   "開啟後，大帝將於早(08:00)、午(13:00)、晚(19:30)為你送上溫暖的提醒。",
						Wrap:   true,
						Size:   linebot.FlexTextSizeTypeSm,
						Color:  "#666666",
						Margin: linebot.FlexComponentMarginTypeMd,
					},
				},
			},
			Footer: &linebot.BoxComponent{
				Type:    linebot.FlexComponentTypeBox,
				Layout:  linebot.FlexBoxLayoutTypeVertical,
				Spacing: linebot.FlexComponentSpacingTypeSm,
				Contents: []linebot.FlexComponent{
					&linebot.ButtonComponent{
						Type:   linebot.FlexComponentTypeButton,
						Style:  bStyle,
						Color:  bColor,
						Action: &linebot.PostbackAction{Label: getBtnText("breakfast", "早餐"), Data: "action=toggle_notify&meal=breakfast"},
					},
					&linebot.ButtonComponent{
						Type:   linebot.FlexComponentTypeButton,
						Style:  lStyle,
						Color:  lColor,
						Action: &linebot.PostbackAction{Label: getBtnText("lunch", "午餐"), Data: "action=toggle_notify&meal=lunch"},
					},
					&linebot.ButtonComponent{
						Type:   linebot.FlexComponentTypeButton,
						Style:  dStyle,
						Color:  dColor,
						Action: &linebot.PostbackAction{Label: getBtnText("dinner", "晚餐"), Data: "action=toggle_notify&meal=dinner"},
					},
				},
			},
		}

		flexMsg := linebot.NewFlexMessage("通知設定", bubble)
		_, _ = bot.ReplyMessage(replyToken, flexMsg).Do()
		return
	}

	if text == "我的收藏" {
		// 支援文字觸發，以免 Rich Menu 沒有更新成功
		handlePostback(ctx, replyToken, userID, "action=show_collection")
		return
	}

	if text == "加入餐廳" {
		reply := linebot.NewTextMessage("請直接貼上 Google Maps 的餐廳網址！")
		reply.WithQuickReplies(linebot.NewQuickReplyItems(
			linebot.NewQuickReplyButton(
				"",
				&linebot.PostbackAction{
					Label:       "點我開啟鍵盤",
					Data:        "action=open_keyboard",
					InputOption: linebot.InputOptionOpenKeyboard,
				},
			),
		))
		_, _ = bot.ReplyMessage(replyToken, reply).Do()
		return
	}

	if text == "食肆雷達" {
		// 確保這時候如果傳送位置，是走正常的食肆雷達流程
		userStates.Store(userID, "waiting_for_radar_loc")

		reply := linebot.NewTextMessage("大帝的法眼已準備好！請傳送你現在的位置，讓大帝為你掃描周遭的隱藏美食！")
		reply.WithQuickReplies(linebot.NewQuickReplyItems(
			linebot.NewQuickReplyButton(
				"",
				linebot.NewLocationAction("點擊傳送我的位置"),
			),
		))
		_, _ = bot.ReplyMessage(replyToken, reply).Do()
		return
	}

	if text == "跋桮" {
		userStates.Store(userID, "waiting_for_bua_pue_loc")

		reply := linebot.NewTextMessage("請傳送你現在的位置，大帝將為你施法搜尋方圓內的命定餐廳！")
		reply.WithQuickReplies(linebot.NewQuickReplyItems(
			linebot.NewQuickReplyButton(
				"",
				linebot.NewLocationAction("點擊傳送我的位置"),
			),
		))
		_, _ = bot.ReplyMessage(replyToken, reply).Do()
		return
	}

	if strings.Contains(text, "maps.app.goo.gl") || strings.Contains(text, "goo.gl/maps") || strings.Contains(text, "google.com/maps") || strings.Contains(text, "google.com/maps/place") {
		// 提取出文字中的網址
		targetURL := extractURL(text)
		if targetURL == "" {
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("偵測到地圖格式，但解析不出有效網址。")).Do()
			return
		}

		// 呼叫核心解析函式
		restaurant, err := parseGoogleMaps(targetURL)
		if err != nil {
			log.Printf("解析 Google Maps 失敗: %v", err)
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("抱歉，這間餐廳的資訊太神祕了，我解析失敗...")).Do()
			return
		}

		// 2. 🗄️ 這裡呼叫你們的資料庫寫入邏輯
		err = saveToDatabase(userID, restaurant)
		if err != nil {
			log.Printf("寫入資料庫失敗: %v", err)
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("解析成功，但存入美食小金庫時發生錯誤...")).Do()
			return
		}

		replyMsg := fmt.Sprintf("🎉 成功捕獲情勒新目標！\n名稱：%s\n經緯度：(%f, %f)\n已完美匯入美食底蘊資料庫！\n\n是否要為此餐廳加入關鍵字（備註）？", restaurant.Name, restaurant.Lat, restaurant.Lng)

		reply := linebot.NewTextMessage(replyMsg)
		reply.WithQuickReplies(linebot.NewQuickReplyItems(
			linebot.NewQuickReplyButton(
				"",
				&linebot.PostbackAction{
					Label: "是",
					Data:  fmt.Sprintf("action=ask_keyword&resName=%s", url.QueryEscape(restaurant.Name)),
				},
			),
			linebot.NewQuickReplyButton(
				"",
				&linebot.PostbackAction{
					Label: "否",
					Data:  "action=cancel_keyword",
				},
			),
		))
		_, _ = bot.ReplyMessage(replyToken, reply).Do()
		return
	}

	v, ok := sessions.Load(userID)
	if !ok {
		_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("請先傳送位置以搜尋附近餐廳")).Do()
		return
	}
	nearby, ok := v.([]Restaurant)
	if !ok {
		sessions.Delete(userID)
		_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("內部錯誤，請重新傳送位置")).Do()
		return
	}
	for _, r := range nearby {
		if strings.TrimSpace(r.Name) == strings.TrimSpace(text) {
			loc := linebot.NewLocationMessage(r.Name, "", r.Lat, r.Lng)
			_, _ = bot.ReplyMessage(replyToken, loc).Do()
			sessions.Delete(userID)
			return
		}
	}
	_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("找不到該餐廳，請確認名稱是否正確")).Do()
}

func extractURL(text string) string {
	words := strings.Fields(text)
	for _, word := range words {
		if strings.HasPrefix(word, "http://") || strings.HasPrefix(word, "https://") {
			return word
		}
	}
	return ""
}

func parseGoogleMaps(mapURL string) (Restaurant, error) {
	apiKey := os.Getenv("GOOGLE_MAPS_API_KEY")
	if apiKey == "" {
		return Restaurant{}, errors.New("需要 GOOGLE_MAPS_API_KEY")
	}

	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return nil }}
	resp, err := client.Get(mapURL)
	if err != nil {
		return Restaurant{}, fmt.Errorf("還原短網址失敗: %v", err)
	}
	defer resp.Body.Close()

	finalURL := resp.Request.URL.String()
	searchQuery := ""
	u, parseErr := url.Parse(finalURL)
	if parseErr == nil {
		if q := u.Query().Get("q"); q != "" {
			searchQuery = q
		}
	}
	if searchQuery == "" && strings.Contains(finalURL, "/maps/place/") {
		parts := strings.Split(finalURL, "/maps/place/")
		if len(parts) > 1 {
			subParts := strings.Split(parts[1], "/")
			if len(subParts) > 0 {
				if decoded, e := url.QueryUnescape(subParts[0]); e == nil {
					searchQuery = strings.ReplaceAll(decoded, "+", " ")
				}
			}
		}
	}
	if searchQuery == "" {
		searchQuery = finalURL
	}

	googleAPIURL := "https://places.googleapis.com/v1/places:searchText"
	jsonPayload := fmt.Sprintf(`{"textQuery": "%s", "languageCode": "zh-TW"}`, searchQuery)
	req, _ := http.NewRequest("POST", googleAPIURL, bytes.NewBuffer([]byte(jsonPayload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Goog-Api-Key", apiKey)
	// 🌟 擴充 FieldMask，抓取更多資料
	req.Header.Set("X-Goog-FieldMask", "places.displayName,places.location,places.rating,places.googleMapsUri,places.photos")

	apiResp, err := client.Do(req)
	if err != nil {
		return Restaurant{}, fmt.Errorf("Google Places API 連線失敗: %v", err)
	}
	defer apiResp.Body.Close()

	type GooglePlacesResponse struct {
		Places []struct {
			Location struct {
				Latitude  float64 `json:"latitude"`
				Longitude float64 `json:"longitude"`
			} `json:"location"`
			DisplayName struct {
				Text string `json:"text"`
			} `json:"displayName"`
			Rating        float64 `json:"rating"`
			GoogleMapsUri string  `json:"googleMapsUri"`
			Photos        []struct {
				Name string `json:"name"`
			} `json:"photos"`
		} `json:"places"`
	}

	var gResp GooglePlacesResponse
	if err := json.NewDecoder(apiResp.Body).Decode(&gResp); err != nil {
		return Restaurant{}, fmt.Errorf("解析 Google JSON 失敗: %v", err)
	}

	if len(gResp.Places) > 0 {
		p := gResp.Places[0]
		res := Restaurant{
			Name:      p.DisplayName.Text,
			Lat:       p.Location.Latitude,
			Lng:       p.Location.Longitude,
			GoogleURL: p.GoogleMapsUri,
			Rating:    p.Rating,
		}

		// 組合照片 URL (如果有照片)
		if len(p.Photos) > 0 {
			res.PhotoURL = fmt.Sprintf("https://places.googleapis.com/v1/%s/media?key=%s&maxHeightPx=400&maxWidthPx=400", p.Photos[0].Name, apiKey)
		} else {
			res.PhotoURL = "https://images.unsplash.com/photo-1546069901-ba9599a7e63c?w=500" // 預設圖片
		}

		return res, nil
	}
	return Restaurant{}, errors.New("Google 官方 API 無法識別")
}

// 寫入檔案時，將新欄位用 `|` 串接在後面，C++ 引擎讀取前 5 個欄位不會受影響
func saveToDatabase(userID string, res Restaurant) error {
	mutex := getUserMutex(userID)
	mutex.Lock()
	defer mutex.Unlock()

	dbPath := getRestaurantDBPath(userID)
	f, err := os.OpenFile(dbPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	// 格式：名稱|0|0|緯度|經度|Google網址|評分|圖片網址|關鍵字
	record := fmt.Sprintf("%s|0|0|%f|%f|%s|%.1f|%s|\n", res.Name, res.Lat, res.Lng, res.GoogleURL, res.Rating, res.PhotoURL)
	_, err = f.WriteString(record)
	return err
}

func updateKeywordInDatabase(userID, resName, keyword string) error {
	mutex := getUserMutex(userID)
	mutex.Lock()
	defer mutex.Unlock()

	dbPath := getRestaurantDBPath(userID)
	input, err := os.ReadFile(dbPath)
	if err != nil {
		return err
	}

	lines := strings.Split(string(input), "\n")
	found := false
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) > 0 && parts[0] == resName {
			// 確保陣列長度至少有 9，不足則補齊
			for len(parts) < 9 {
				parts = append(parts, "")
			}
			parts[8] = keyword // 更新關鍵字
			lines[i] = strings.Join(parts, "|")
			found = true
			break
		}
	}

	if !found {
		return fmt.Errorf("找不到餐廳: %s", resName)
	}

	output := strings.Join(lines, "\n")
	return os.WriteFile(dbPath, []byte(output), 0644)
}

func deleteRestaurantFromDatabase(userID, resName string) error {
	mutex := getUserMutex(userID)
	mutex.Lock()
	defer mutex.Unlock()

	dbPath := getRestaurantDBPath(userID)
	input, err := os.ReadFile(dbPath)
	if err != nil {
		return err
	}

	lines := strings.Split(string(input), "\n")
	var newLines []string
	found := false

	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) > 0 && parts[0] == resName {
			found = true
			continue // 略過這行（也就是刪除）
		}
		newLines = append(newLines, line)
	}

	if !found {
		return fmt.Errorf("找不到餐廳: %s", resName)
	}

	output := strings.Join(newLines, "\n") + "\n"
	return os.WriteFile(dbPath, []byte(output), 0644)
}

func createRestaurantBubble(userID string, res Restaurant) *linebot.BubbleContainer {
	// 1. 動態生成 5 顆星星
	var stars []linebot.FlexComponent
	ratingInt := int(res.Rating + 0.5) // 四捨五入
	for i := 1; i <= 5; i++ {
		iconURL := "https://developers-resource.landpress.line.me/fx/img/review_gold_star_28.png"
		if i > ratingInt {
			iconURL = "https://developers-resource.landpress.line.me/fx/img/review_gray_star_28.png"
		}
		stars = append(stars, &linebot.IconComponent{
			Type: linebot.FlexComponentTypeIcon,
			Size: linebot.FlexIconSizeTypeSm,
			URL:  iconURL,
		})
	}
	// 加上分數文字
	stars = append(stars, &linebot.TextComponent{
		Type:   linebot.FlexComponentTypeText,
		Text:   fmt.Sprintf("%.1f", res.Rating),
		Size:   linebot.FlexTextSizeTypeSm,
		Color:  "#999999",
		Margin: linebot.FlexComponentMarginTypeMd,
		Flex:   linebot.IntPtr(0),
	})

	// ⭐️ 將 Body 的內容先組裝在一個 slice 裡
	bodyContents := []linebot.FlexComponent{
		&linebot.TextComponent{
			Type:   linebot.FlexComponentTypeText,
			Text:   res.Name,
			Weight: linebot.FlexTextWeightTypeBold,
			Size:   linebot.FlexTextSizeTypeXl,
		},
		&linebot.BoxComponent{
			Type:     linebot.FlexComponentTypeBox,
			Layout:   linebot.FlexBoxLayoutTypeBaseline,
			Margin:   linebot.FlexComponentMarginTypeMd,
			Contents: stars, // 塞入生成的星星陣列
		},
	}

	// 若有關鍵字，則加入一個標籤 (Tag)，獨立成為一個 Box
	if res.Keyword != "" {
		bodyContents = append(bodyContents, &linebot.BoxComponent{
			Type:            linebot.FlexComponentTypeBox,
			Layout:          linebot.FlexBoxLayoutTypeBaseline,
			BackgroundColor: "#db4437",
			CornerRadius:    "sm",
			PaddingAll:      "2px",
			PaddingStart:    "4px",
			PaddingEnd:      "4px",
			Margin:          linebot.FlexComponentMarginTypeMd,
			Flex:            linebot.IntPtr(0),
			Contents: []linebot.FlexComponent{
				&linebot.TextComponent{
					Type:   linebot.FlexComponentTypeText,
					Text:   res.Keyword,
					Size:   linebot.FlexTextSizeTypeXs,
					Color:  "#ffffff",
					Weight: linebot.FlexTextWeightTypeBold,
					Align:  linebot.FlexComponentAlignTypeCenter,
				},
			},
		})
	}

	// 最後加入距離與時間資訊
	bodyContents = append(bodyContents, &linebot.BoxComponent{
		Type:    linebot.FlexComponentTypeBox,
		Layout:  linebot.FlexBoxLayoutTypeVertical,
		Margin:  linebot.FlexComponentMarginTypeLg,
		Spacing: linebot.FlexComponentSpacingTypeSm,
		Contents: []linebot.FlexComponent{
			&linebot.BoxComponent{
				Type:    linebot.FlexComponentTypeBox,
				Layout:  linebot.FlexBoxLayoutTypeBaseline,
				Spacing: linebot.FlexComponentSpacingTypeSm,
				Contents: []linebot.FlexComponent{
					&linebot.TextComponent{Type: linebot.FlexComponentTypeText, Text: fmt.Sprintf("步行 %.0f m (約 %d 分鐘)", res.DistanceM, res.Minutes), Wrap: true, Color: "#666666", Size: linebot.FlexTextSizeTypeSm, Flex: linebot.IntPtr(5)},
				},
			},
		},
	})

	// 2. 避免空網址導致點擊崩潰
	actionURI := res.GoogleURL
	if actionURI == "" {
		actionURI = "https://maps.google.com"
	}

	baseURL := getBaseURL()
	finalURI := actionURI
	if baseURL != "" {
		finalURI = fmt.Sprintf("%s/go-to-maps?userId=%s&resName=%s&target=%s", baseURL, userID, url.QueryEscape(res.Name), url.QueryEscape(actionURI))
	}

	// 3. 建立並回傳完整 Bubble
	return &linebot.BubbleContainer{
		Type: linebot.FlexContainerTypeBubble,
		Hero: &linebot.ImageComponent{
			Type:        linebot.FlexComponentTypeImage,
			URL:         res.PhotoURL,
			Size:        linebot.FlexImageSizeTypeFull,
			AspectRatio: linebot.FlexImageAspectRatioType20to13,
			AspectMode:  linebot.FlexImageAspectModeTypeCover,
			Action:      linebot.NewURIAction("view image", actionURI),
		},
		Body: &linebot.BoxComponent{
			Type:     linebot.FlexComponentTypeBox,
			Layout:   linebot.FlexBoxLayoutTypeVertical,
			Contents: bodyContents, // 使用上面組裝好的 slice
		},
		Footer: &linebot.BoxComponent{
			Type:    linebot.FlexComponentTypeBox,
			Layout:  linebot.FlexBoxLayoutTypeVertical,
			Spacing: linebot.FlexComponentSpacingTypeSm,
			Contents: []linebot.FlexComponent{
				&linebot.ButtonComponent{
					Type:   linebot.FlexComponentTypeButton,
					Style:  linebot.FlexButtonStyleTypeLink,
					Height: linebot.FlexButtonHeightTypeSm,
					Action: linebot.NewURIAction("從 Google Maps 打開", finalURI),
				},
			},
			Flex: linebot.IntPtr(0),
		},
	}
}

func handlePostback(ctx context.Context, replyToken, userID, data string) {
	if data == "action=list_delete_restaurants" {
		v, ok := sessions.Load(userID)
		if !ok {
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("找不到你剛才搜尋的餐廳清單，請重新傳送位置！")).Do()
			return
		}
		nearby, ok := v.([]Restaurant)
		if !ok || len(nearby) == 0 {
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("找不到你剛才搜尋的餐廳清單，請重新傳送位置！")).Do()
			return
		}

		var buttons []linebot.FlexComponent
		for i, r := range nearby {
			if i >= 9 { // 配合前面只顯示 9 間
				break
			}
			label := r.Name
			if len([]rune(label)) > 20 {
				label = string([]rune(label)[:19]) + "…"
			}
			buttons = append(buttons, &linebot.ButtonComponent{
				Type:   linebot.FlexComponentTypeButton,
				Style:  linebot.FlexButtonStyleTypeSecondary,
				Margin: linebot.FlexComponentMarginTypeSm,
				Action: &linebot.PostbackAction{
					Label: label,
					Data:  fmt.Sprintf("action=confirm_delete&resName=%s", url.QueryEscape(r.Name)),
				},
			})
		}

		bubble := &linebot.BubbleContainer{
			Type: linebot.FlexContainerTypeBubble,
			Body: &linebot.BoxComponent{
				Type:   linebot.FlexComponentTypeBox,
				Layout: linebot.FlexBoxLayoutTypeVertical,
				Contents: []linebot.FlexComponent{
					&linebot.TextComponent{
						Type:   linebot.FlexComponentTypeText,
						Text:   "請選擇要刪除的餐廳：",
						Weight: linebot.FlexTextWeightTypeBold,
					},
				},
			},
			Footer: &linebot.BoxComponent{
				Type:     linebot.FlexComponentTypeBox,
				Layout:   linebot.FlexBoxLayoutTypeVertical,
				Contents: buttons,
			},
		}

		flexMsg := linebot.NewFlexMessage("請選擇要刪除的餐廳", bubble)
		if _, err := bot.ReplyMessage(replyToken, flexMsg).Do(); err != nil {
			log.Printf("發送清單失敗: %v", err)
		}
		return
	}

	if strings.HasPrefix(data, "action=confirm_delete") {
		values, err := url.ParseQuery(data)
		if err != nil {
			return
		}
		resName := values.Get("resName")
		if resName == "" {
			return
		}

		replyMsg := fmt.Sprintf("確定要將「%s」從資料庫中刪除嗎？", resName)
		reply := linebot.NewTextMessage(replyMsg)
		reply.WithQuickReplies(linebot.NewQuickReplyItems(
			linebot.NewQuickReplyButton(
				"",
				&linebot.PostbackAction{
					Label: "是",
					Data:  fmt.Sprintf("action=do_delete&resName=%s", url.QueryEscape(resName)),
				},
			),
			linebot.NewQuickReplyButton(
				"",
				&linebot.PostbackAction{
					Label: "否",
					Data:  "action=cancel_delete",
				},
			),
		))
		_, _ = bot.ReplyMessage(replyToken, reply).Do()
		return
	}

	if strings.HasPrefix(data, "action=do_delete") {
		values, err := url.ParseQuery(data)
		if err != nil {
			return
		}
		resName := values.Get("resName")
		if resName == "" {
			return
		}

		err = deleteRestaurantFromDatabase(userID, resName)
		if err != nil {
			log.Printf("刪除餐廳失敗: %v", err)
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("刪除失敗，請稍後再試。")).Do()
			return
		}

		_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage(fmt.Sprintf("已成功將「%s」從資料庫中刪除！", resName))).Do()
		return
	}

	if data == "action=cancel_delete" {
		_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("了解，已取消刪除操作。")).Do()
		return
	}

	if strings.HasPrefix(data, "action=ask_keyword") {
		// 解析 resName
		values, err := url.ParseQuery(data)
		if err != nil {
			return
		}
		resName := values.Get("resName")
		if resName == "" {
			return
		}

		userStates.Store(userID, "waiting_for_keyword|"+resName)

		reply := linebot.NewTextMessage(fmt.Sprintf("請輸入你要為「%s」加入的關鍵字：", resName))
		reply.WithQuickReplies(linebot.NewQuickReplyItems(
			linebot.NewQuickReplyButton(
				"",
				&linebot.PostbackAction{
					Label:       "點我開啟鍵盤",
					Data:        "action=open_keyboard",
					InputOption: linebot.InputOptionOpenKeyboard,
				},
			),
		))
		_, _ = bot.ReplyMessage(replyToken, reply).Do()
		return
	}

	if data == "action=show_collection" {
		baseURL := getBaseURL()
		if baseURL == "" {
			_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage("無法取得伺服器網址，請稍後再試。")).Do()
			return
		}

		mapURL := fmt.Sprintf("%s/my-collection?userId=%s", baseURL, userID)
		replyMsg := fmt.Sprintf("大帝已將你的小金庫奉上！請移駕大帝秘境檢視：\n%s", mapURL)
		_, _ = bot.ReplyMessage(replyToken, linebot.NewTextMessage(replyMsg)).Do()
	}
}

func collectionWebHandler(w http.ResponseWriter, r *http.Request) {
	// 提取 userId 參數
	userId := r.URL.Query().Get("userId")
	if userId == "" {
		http.Error(w, "缺少 userId 參數", http.StatusBadRequest)
		return
	}

	// 讀取該用戶的個人餐廳資料庫
	userRestaurants, err := readUserRestaurants(userId)
	if err != nil {
		http.Error(w, "無法讀取小金庫", http.StatusInternalServerError)
		return
	}

	// 建立一串給前端 JavaScript 讀取的座標陣列字串
	var markersData []string
	for _, res := range userRestaurants {
		// Escape quotes in name
		escapedName := strings.ReplaceAll(res.Name, `"`, `\"`)

		googleURL := res.GoogleURL
		if googleURL == "" {
			googleURL = fmt.Sprintf("https://www.google.com/maps/search/?api=1&query=%f,%f", res.Lat, res.Lng)
		}

		markersData = append(markersData, fmt.Sprintf(`{"name": "%s", "lat": %f, "lng": %f, "googleUrl": "%s"}`, escapedName, res.Lat, res.Lng, googleURL))
	}
	jsArray := "[" + strings.Join(markersData, ",") + "]"

	// 3. 噴出一個純前端、使用免費 OpenStreetMap 渲染的漂亮 HTML 頁面
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `
    <!DOCTYPE html>
    <html>
    <head>
        <title>飽聲大帝的美食秘笈</title>
        <meta name="viewport" content="width=device-width, initial-scale=1.0">
        <link rel="stylesheet" href="https://unpkg.com/leaflet@1.9.4/dist/leaflet.css" />
        <script src="https://unpkg.com/leaflet@1.9.4/dist/leaflet.js"></script>
        <style>
            body, html, #map { margin: 0; padding: 0; height: 100%%; width: 100%%; font-family: sans-serif; }
            .custom-popup { font-weight: bold; text-align: center; }
            .nav-btn { display: block; margin-top: 5px; color: #fff; background: #db4437; padding: 5px 10px; text-decoration: none; border-radius: 4px; }
        </style>
    </head>
    <body>
        <div id="map"></div>
        <script>
            // 以師大本部為中心初始化地圖
            var map = L.map('map').setView([25.0258, 121.5273], 14);
            L.tileLayer('https://{s}.tile.openstreetmap.org/{z}/{x}/{y}.png', {
                attribution: '&copy; OpenStreetMap contributors'
            }).addTo(map);

            // 💡 注入從 Go 撈出來的餐廳資料庫
            var restaurants = %s;

            // 把所有餐廳變成地圖上的大頭針
            restaurants.forEach(function(r) {
                var popupContent = "<div class='custom-popup'>" + r.name + 
                                   "<a class='nav-btn' href='" + r.googleUrl + "' target='_blank'>Google 導航 🧭</a></div>";
                
                L.marker([r.lat, r.lng]).addTo(map).bindPopup(popupContent);
            });
        </script>
    </body>
    </html>
    `, jsArray)
}

func getBaseURL() string {
	baseURL := os.Getenv("BASE_URL")
	if baseURL == "" {
		baseURL = dynamicBaseURL
	}
	return baseURL
}

func goToMapsHandler(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("userId")
	resName := r.URL.Query().Get("resName")
	target := r.URL.Query().Get("target")

	if userID == "" || resName == "" || target == "" {
		http.Error(w, "Missing parameters", http.StatusBadRequest)
		return
	}

	dineMutex.Lock()
	defer dineMutex.Unlock()

	counts := make(map[string]int)
	if fileBytes, err := os.ReadFile(dineCountsFile); err == nil {
		json.Unmarshal(fileBytes, &counts)
	}

	key := userID + "|" + resName
	counts[key]++
	currentCount := counts[key]

	if newBytes, err := json.MarshalIndent(counts, "", "  "); err == nil {
		os.WriteFile(dineCountsFile, newBytes, 0644)
	}

	if currentCount > 0 && currentCount%30 == 0 {
		msg := fmt.Sprintf("太驚人了吧！這已經是你第 %d 次在【%s】用餐了！簡直是真愛啊！😲", currentCount, resName)
		if _, err := bot.PushMessage(userID, linebot.NewTextMessage(msg)).Do(); err != nil {
			log.Printf("Push message failed: %v", err)
		}
	}

	http.Redirect(w, r, target, http.StatusFound)
}
