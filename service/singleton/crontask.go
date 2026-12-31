package singleton

import (
	"bytes"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/xos/serverstatus/db"
	"github.com/xos/serverstatus/model"
	pb "github.com/xos/serverstatus/proto"
)

var (
	Cron               *cron.Cron
	Crons              map[uint64]*model.Cron // [CrondID] -> *model.Cron
	CronLock           sync.RWMutex
	cronScheduleParser = cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
)

// ValidateCronScheduler 校验含秒位的 6 段 Cron 表达式，不向调度器注入空任务
func ValidateCronScheduler(spec string) error {
	_, err := cronScheduleParser.Parse(spec)
	return err
}

func InitCronTask() {
	Cron = cron.New(cron.WithSeconds(), cron.WithLocation(Loc))
	Crons = make(map[uint64]*model.Cron)

	// 每天的3:30 对 监控记录 和 流量记录 进行清理（3天前数据）
	if _, err := Cron.AddFunc("0 30 3 * * *", func() {
		count, err := CleanMonitorHistory() // 处理返回值
		if err != nil {
			log.Printf("清理监控历史记录失败: %v", err)
		} else if count > 0 {
			log.Printf("清理监控历史记录成功，共清理 %d 条记录", count)
		}
	}); err != nil {
		panic(err)
	}

	// 每6小时清理一次监控历史记录，避免数据积累过多
	if _, err := Cron.AddFunc("0 0 */6 * * *", func() {
		count, err := CleanMonitorHistory()
		if err != nil {
			log.Printf("定时清理监控历史记录失败: %v", err)
		} else if count > 0 {
			log.Printf("定时清理监控历史记录完成，共清理 %d 条记录", count)
		}
	}); err != nil {
		panic(err)
	}

	// 以下任务仅在非BadgerDB模式下注册，因为它们依赖GORM
	if Conf == nil || Conf.DatabaseType != "badger" {
		// 改为每30分钟同步一次所有服务器的累计流量，降低频率
		if _, err := Cron.AddFunc("0 */30 * * * *", SyncAllServerTrafficFromDB); err != nil {
			panic(err)
		}

		// 改为每15分钟保存一次流量数据到数据库，进一步降低频率
		if _, err := Cron.AddFunc("0 */15 * * * *", SaveAllTrafficToDB); err != nil {
			panic(err)
		}
	} else {
		log.Println("BadgerDB模式：跳过注册GORM相关的定时任务")

		// 每天凌晨 4:15 执行一次深度 value log GC，作为低峰期空间回收补充
		if _, err := Cron.AddFunc("0 15 4 * * *", func() {
			runBadgerValueLogGC("nightly-deep", 0.55, 20)
		}); err != nil {
			panic(err)
		}
	}
}

// loadCronTasks 加载计划任务
func loadCronTasks() {
	log.Println("加载计划任务...")
	if Cron == nil {
		InitCronTask()
	}

	// 如果使用BadgerDB，从BadgerDB加载定时任务
	if Conf.DatabaseType == "badger" {
		log.Println("BadgerDB模式：从BadgerDB加载定时任务")
		loadCronTasksFromBadgerDB()
		// 启动定时器服务
		Cron.Start()
		return
	}

	// 以下是SQLite的处理逻辑
	var crons []model.Cron

	// 使用GORM (SQLite) 加载计划任务
	err := DB.Find(&crons).Error
	if err != nil {
		log.Printf("加载计划任务失败: %v", err)
		// 即使失败也要启动Cron服务
		Cron.Start()
		return
	}

	var taskErr error
	var notificationTagList []string
	notificationMsgMap := make(map[string]*bytes.Buffer)
	for i := 0; i < len(crons); i++ {
		crons[i].EnsureEnableDefault()
		// 旧版本计划任务可能不存在通知组 为其添加默认通知组
		if crons[i].NotificationTag == "" {
			crons[i].NotificationTag = "default"
			DB.Save(&crons[i])
		}
		// 触发任务类型或已停用的任务无需注册到定时调度器
		if crons[i].TaskType == model.CronTypeTriggerTask || !crons[i].Enabled() {
			crons[i].CronJobID = 0
			Crons[crons[i].ID] = &crons[i]
			continue
		}
		// 注册计划任务
		crons[i].CronJobID, taskErr = Cron.AddFunc(crons[i].Scheduler, CronTrigger(crons[i]))
		if taskErr == nil {
			Crons[crons[i].ID] = &crons[i]
		} else {
			Crons[crons[i].ID] = &crons[i]
			// 当前通知组首次出现 将其加入通知组列表并初始化通知组消息缓存
			if _, ok := notificationMsgMap[crons[i].NotificationTag]; !ok {
				notificationTagList = append(notificationTagList, crons[i].NotificationTag)
				notificationMsgMap[crons[i].NotificationTag] = bytes.NewBufferString("")
				notificationMsgMap[crons[i].NotificationTag].WriteString("调度失败的计划任务：[")
			}
			notificationMsgMap[crons[i].NotificationTag].WriteString(fmt.Sprintf("%d,", crons[i].ID))
		}
	}
	// 向注册错误的计划任务所在通知组发送通知 - 使用安全通知池
	for _, tag := range notificationTagList {
		notificationMsgMap[tag].WriteString("] 这些任务将无法正常执行,请进入后点重新修改保存。")
		SafeSendNotification(tag, notificationMsgMap[tag].String(), nil)
	}

	// 启动定时器服务
	Cron.Start()
}

// loadCronTasksFromBadgerDB 从BadgerDB加载定时任务
func loadCronTasksFromBadgerDB() {
	if db.DB == nil {
		log.Println("BadgerDB未初始化，跳过加载定时任务")
		return
	}

	// 从BadgerDB获取所有定时任务
	cronOps := db.NewCronOps(db.DB)
	crons, err := cronOps.GetAllCrons()
	if err != nil {
		log.Printf("从BadgerDB加载定时任务失败: %v", err)
		return
	}

	log.Printf("从BadgerDB加载了 %d 个定时任务", len(crons))

	var taskErr error
	var notificationTagList []string
	notificationMsgMap := make(map[string]*bytes.Buffer)

	for i := 0; i < len(crons); i++ {
		crons[i].EnsureEnableDefault()

		// 旧版本计划任务可能不存在通知组 为其添加默认通知组
		if crons[i].NotificationTag == "" {
			crons[i].NotificationTag = "default"
			// 更新到BadgerDB
			if err := cronOps.SaveCron(crons[i]); err != nil {
				log.Printf("更新定时任务通知组失败: %v", err)
			}
		}

		// 触发任务类型无需注册到cron调度器
		if crons[i].TaskType == model.CronTypeTriggerTask {
			crons[i].CronJobID = 0
			Crons[crons[i].ID] = crons[i]
			log.Printf("加载触发任务: %s (ID: %d, 启用: %t)", crons[i].Name, crons[i].ID, crons[i].Enabled())
			continue
		}

		// 已停用的定时任务只加载到内存列表，不注册到cron调度器
		if !crons[i].Enabled() {
			crons[i].CronJobID = 0
			Crons[crons[i].ID] = crons[i]
			log.Printf("定时任务处于停用状态，跳过调度注册: %s (ID: %d)", crons[i].Name, crons[i].ID)
			continue
		}

		// 注册计划任务到cron调度器
		crons[i].CronJobID, taskErr = Cron.AddFunc(crons[i].Scheduler, CronTrigger(*crons[i]))
		if taskErr == nil {
			Crons[crons[i].ID] = crons[i] // 注意：crons[i] 已经是指针类型
			log.Printf("成功注册定时任务: %s (ID: %d, 调度: %s, 推送成功通知: %t)",
				crons[i].Name, crons[i].ID, crons[i].Scheduler, crons[i].PushSuccessful)
		} else {
			Crons[crons[i].ID] = crons[i]
			log.Printf("注册定时任务失败: %s (ID: %d), 错误: %v", crons[i].Name, crons[i].ID, taskErr)
			// 当前通知组首次出现 将其加入通知组列表并初始化通知组消息缓存
			if _, ok := notificationMsgMap[crons[i].NotificationTag]; !ok {
				notificationTagList = append(notificationTagList, crons[i].NotificationTag)
				notificationMsgMap[crons[i].NotificationTag] = bytes.NewBufferString("")
				notificationMsgMap[crons[i].NotificationTag].WriteString("调度失败的计划任务：[")
			}
			notificationMsgMap[crons[i].NotificationTag].WriteString(fmt.Sprintf("%d,", crons[i].ID))
		}
	}

	// 向注册错误的计划任务所在通知组发送通知
	for _, tag := range notificationTagList {
		notificationMsgMap[tag].WriteString("] 这些任务将无法正常执行,请进入后点重新修改保存。")
		SafeSendNotification(tag, notificationMsgMap[tag].String(), nil)
	}

}

// RecordCronExecutionResult 线程安全地更新计划任务的最近执行时间和执行结果（同步内存与数据库）
func RecordCronExecutionResult(cronID uint64, executedAt time.Time, successful bool) {
	if executedAt.IsZero() {
		executedAt = time.Now()
	}

	CronLock.Lock()
	cr := Crons[cronID]
	var snapshot model.Cron
	if cr != nil {
		cr.LastExecutedAt = executedAt
		cr.LastResult = successful
		cr.EnsureEnableDefault()
		snapshot = *cr
	}
	CronLock.Unlock()

	if cr == nil {
		return
	}

	if Conf != nil && Conf.DatabaseType == "badger" {
		if db.DB != nil {
			cronOps := db.NewCronOps(db.DB)
			if err := cronOps.SaveCron(&snapshot); err != nil {
				log.Printf("BadgerDB更新任务执行结果失败: %v", err)
			} else {
				log.Printf("任务 %s 执行完成，执行时间: %s, 结果: %t", snapshot.Name, snapshot.LastExecutedAt.Format("2006-01-02 15:04:05"), successful)
			}
		}
	} else if DB != nil {
		// 使用 map 更新避免 GORM 忽略 LastResult=false 零值
		if err := DB.Model(&model.Cron{}).Where("id = ?", cronID).Updates(map[string]interface{}{
			"last_executed_at": executedAt,
			"last_result":      successful,
		}).Error; err != nil {
			log.Printf("SQLite更新任务执行结果失败: %v", err)
		}
	}
}

func ManualTrigger(c model.Cron) {
	cronTrigger(c, true)()
}

func SendTriggerTasks(taskIDs []uint64, triggerServer uint64) {
	CronLock.RLock()
	var cronLists []*model.Cron
	for _, taskID := range taskIDs {
		if c, ok := Crons[taskID]; ok && c != nil && c.Enabled() {
			cronLists = append(cronLists, c)
		}
	}
	CronLock.RUnlock()

	// 依次调用CronTrigger发送任务
	for _, c := range cronLists {
		// 使用Goroutine池执行CronTrigger，防止泄漏
		func(cron *model.Cron) {
			if TriggerTaskPool != nil {
				task := func() {
					CronTrigger(*cron, triggerServer)()
				}
				if !TriggerTaskPool.Submit(task) {
					// 如果池满了，直接执行但不创建新goroutine
					CronTrigger(*cron, triggerServer)()
				}
			} else {
				// 如果池还未初始化，直接执行
				CronTrigger(*cron, triggerServer)()
			}
		}(c)
	}
}

func CronTrigger(cr model.Cron, triggerServer ...uint64) func() {
	return cronTrigger(cr, false, triggerServer...)
}

func cronTrigger(cr model.Cron, allowDisabled bool, triggerServer ...uint64) func() {
	taskID := cr.ID // 只保存任务ID，不保存整个任务对象
	return func() {
		// 动态获取最新的任务对象，而不是使用闭包捕获的旧对象
		CronLock.RLock()
		currentCr := Crons[taskID]
		var crSnapshot model.Cron
		if currentCr != nil {
			crSnapshot = *currentCr
		}
		CronLock.RUnlock()

		if currentCr == nil {
			if allowDisabled && cr.ID != 0 {
				crSnapshot = cr
			} else {
				log.Printf("警告：找不到任务ID=%d的配置，跳过执行", taskID)
				return
			}
		}

		if !allowDisabled && !crSnapshot.Enabled() {
			return
		}

		// 使用最新的任务对象
		cr = crSnapshot

		crIgnoreMap := make(map[uint64]bool)
		for j := 0; j < len(cr.Servers); j++ {
			crIgnoreMap[cr.Servers[j]] = true
		}
		if cr.Cover == model.CronCoverAlertTrigger {
			if len(triggerServer) == 0 {
				return
			}
			dispatched := false
			failedOffline := false
			ServerLock.RLock()
			if s, ok := ServerList[triggerServer[0]]; ok && s != nil {
				if s.TaskStream != nil {
					if sendErr := s.TaskStream.Send(&pb.Task{
						Id:   cr.ID,
						Data: cr.Command,
						Type: model.TaskTypeCommand,
					}); sendErr == nil {
						dispatched = true
					} else {
						failedOffline = true
					}
				} else {
					failedOffline = true
					// 保存当前服务器状态信息 - 手动复制避免并发安全问题
					curServer := model.Server{
						Common: model.Common{
							ID: s.ID,
						},
						Name:       s.Name,
						Tag:        s.Tag,
						Note:       s.Note,
						PublicNote: s.PublicNote,
						IsOnline:   s.IsOnline,
						LastActive: s.LastActive,
						LastOnline: s.LastOnline,
					}
					SafeSendNotification(cr.NotificationTag, fmt.Sprintf("[任务失败] %s，服务器 %s 离线，无法执行。", cr.Name, s.Name), nil, &curServer)
				}
			}
			ServerLock.RUnlock()
			if !dispatched && failedOffline {
				RecordCronExecutionResult(cr.ID, time.Now(), false)
			}
			return
		}

		dispatchedCount := 0
		offlineCount := 0
		ServerLock.RLock()
		for _, s := range ServerList {
			if s == nil {
				continue
			}
			if cr.Cover == model.CronCoverAll && crIgnoreMap[s.ID] {
				continue
			}
			if cr.Cover == model.CronCoverIgnoreAll && !crIgnoreMap[s.ID] {
				continue
			}
			if s.TaskStream != nil {
				if sendErr := s.TaskStream.Send(&pb.Task{
					Id:   cr.ID,
					Data: cr.Command,
					Type: model.TaskTypeCommand,
				}); sendErr == nil {
					dispatchedCount++
				} else {
					offlineCount++
				}
			} else {
				offlineCount++
				// 保存当前服务器状态信息 - 手动复制避免并发安全问题
				curServer := model.Server{
					Common: model.Common{
						ID: s.ID,
					},
					Name:       s.Name,
					Tag:        s.Tag,
					Note:       s.Note,
					PublicNote: s.PublicNote,
					IsOnline:   s.IsOnline,
					LastActive: s.LastActive,
					LastOnline: s.LastOnline,
				}
				SafeSendNotification(cr.NotificationTag, fmt.Sprintf("[任务失败] %s，服务器 %s 离线，无法执行。", cr.Name, s.Name), nil, &curServer)
			}
		}
		ServerLock.RUnlock()

		// 当所有目标服务器均离线或发送失败导致无任何探针能回报结果时，立即记录本次执行结果为失败
		if dispatchedCount == 0 && offlineCount > 0 {
			RecordCronExecutionResult(cr.ID, time.Now(), false)
		}
	}
}
