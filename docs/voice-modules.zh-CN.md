# 语音检测与模组兼容性

先看「语音检测」里这通电话的**来电网络**。同一张 SIM 的 VoWiFi 和基站直连可能使用完全不同的音频通道。

- **VoWiFi** 由 VoCat 接收运营商的来电信令和语音包。完成 SIM 鉴权、IMS 语音注册并收到兼容的音频后，主机可直接录音，无需模组声卡。
- **基站直连** 由模组处理 VoLTE 或可用的 2G/3G 语音。模组要能接到电话、确认是哪通来电，还要能导出对方的声音。能收短信、能上网或显示 4G 信号，均不足以证明这些条件成立。

在设备或 eSIM 的「卡策略」中，按 ICCID 选择「仅记录来电」「自动拒接」或「自动接听并录音」。默认只记录，不干预响铃。VoCat 禁止语音外呼。验证时请用另一部电话拨入，提前告知来电方会录音。

## 两台设备同时来电

同一台 Linux 主机上的不同模组可以同时处理来电。每张卡单独读取来电策略。例如，DJI 自动接听录音时，EC20 仍可按用户选择保持响铃、拒接或录音。两台都开启录音时，每通来电在「语音检测」中各有一条记录和一份独立音频。挂断其中一路不会主动挂断另一路。启用在线转写后，录音按队列逐条转写，不占用通话控制接口。

- 基站直连时，每台模组独立查询通话列表。查询响应慢或临时失败时，其他设备仍可处理新来电。控制前会核对当前卡和来电，USB 重连或换卡前的旧结果不能触发自动接听。
- 使用外接音频时，每台设备需要独立的下行输入。若两台共用同一个输入，即使只有一台响铃也不会自动接听录音，来电仍会留在列表中。建议使用稳定的声卡 ID，例如 `plughw:ModemA,0` 和 `plughw:ModemB,0`。模组内录与软件 VoWiFi 录音不需要共享主机声卡。
- 同一模组的呼叫等待或多方通话没有独立的录音保证。无法核实唯一来电时，系统只记录来电，不自动干预。

实拨验收时可从两部外部电话分别拨入，接通后各说不同的测试短句。先挂断一路，另一路继续说几秒再挂断。检查来电设备、卡片、录音内容和结束时间是否一一对应。

## 基站直连兼容矩阵

表中的“候选”表示有文档或能力查询依据，仍需用具体模组、固件、SIM 和当地运营商验证。只收到响铃提示而无法核实目标通话时，VoCat 只记来电，不自动接听或拒接。以下各行均未完成基站直连录音实拨验收。

| 模组或后端 | 来电检测与控制 | 对方声音的录制方式及限制 |
| --- | --- | --- |
| DJI 一代 4G | 需确认基站来电出现在通话列表中 | **内录候选**。部分固件列出 WAV 与下行选项，仍需验证实际录音与文件导出。 |
| 移远 EC20F | 有[接通后双向通话的用户报告](https://forumschinese.quectel.com/t/topic/3357)，运营商配置仍影响 VoLTE | **内录候选**。按固件核实下行录音和文件导出能力。 |
| 其他 EC20、EC25、EG25 | 支持语音的版本可按下文检查 | 按能力选择内录或专用音频输入。[移远技术支持已确认](https://forums.quectel.com/t/can-i-record-incoming-outgoing-call-with-ec20-module/37380) EC20CEHCR06A06M1G 不支持 `QAUDRD`。不要按 EC20F 名称或相同 USB 标识推断固件功能。 |
| 移远 EC200U、EG915U | 需确认具体语音版和来电控制能力 | [移远音频说明第 2.3.3 节](https://www.quectel.com/content/uploads/2024/02/Quectel_EC200UEG915U_Series_Audio_Application_Note_V1.2.pdf#page=11) 说明了通话内下行录音。文件读取仍须匹配[该系列的文件接口](https://www.quectel.com/content/uploads/2024/02/Quectel_EC200UEG91xU_Series_FILE_Application_Note_V1.4.pdf)。 |
| 移远 EC200A、EC600M 等 | 需核实完整型号、固件及来电列表 | [移远 ECx00x 系列音频说明第 2.10 节（镜像）](https://manuals.plus/m/1c9ae085863b83ad71aeb880c6cc42420e2d77328e3377cde62ccd73f06cec8c_optim.pdf#page=21)列出 WAV 及下行选项，需按实际固件核实录音与导出。 |
| 其他 EC200、README 所称 EG600 | 控制和录音能力待核实 | 请按完整型号验证。EC600M 的资料不能证明 EG600 也支持内录。 |
| 中移 ML307A-DSLN、ML307A-GSLN、ML307S | 可核对标准接听与挂断命令 | 有模拟扬声器输出。载板需引出该信号并经适配的采集硬件提供给 Linux，或提供经验证的独立通话音频输入。 |
| 中移 ML307A-DL | AT 手册列出接听和通话列表，挂断使用 `ATH`，不支持 `AT+CHUP` | 硬件手册明确排除上述模拟音频接口，未确认有其他下行取音方式。 |
| 中移 ML307R、ML307A-DCLN、ML307A-GCLN、ML307G-DL | 参考手册明确排除相关呼叫控制 | 无法用这组 AT 命令安全完成自动接听录音。 |
| 中移 ML307A-E5、其他 ML307 和 OEM 固件 | 具体版本待核实 | 需同时确认通话控制及专用音频输入，不能仅凭 ML307 产品名启用。 |
| ZXIC UZ901，USB `19d2:0536` | 项目验证的固件对 `AT+CLCC` 返回 `+CME ERROR: 6003`。仅在收到可识别响铃上报时记录。 | 缺少目标通话确认，不自动控制或录音。其他中兴产品不套用此结论。见[项目设备适配](../internal/modem/at_profile.go)。 |
| 410 WiFi 棒、高通 OpenStick | 有可用 AT 口时核实 `AT+CLCC`。原生 QMI 设备需核实 VOICE 服务是否提供来电列表和控制，见下节。 | 设备还需把通话下行送到 Linux 可读的专用音频输入。仅有 QMI 控制口不能证明可以录音。 |
| USB SIM 读卡器（PC/SC） | 读卡器只提供卡片访问和鉴权，没有蜂窝无线收发能力 | 不支持基站直连。可走下文的 VoWiFi 通道。 |

中移型号以[中移物联《4G 系列 AT 指令手册》V1.8.1 第 4 章及第 5.5 节](https://m5stack-doc.oss-cn-shenzhen.aliyuncs.com/1189/AT_Commands_Reference_Guide_4G_Series_V1.8.1.pdf#page=38)列出的例外为准。该版手册对 VoLTE 的 `ATS0` 只列出关闭选项。按卡处理来电应在确认唯一目标后使用 `ATA`，不要打开全局自动接听。

[中移物联《硬件兼容性手册 ML307 系列》V3.1.0 第 4.8.1 节（镜像）](https://whycan.com/files/202412/ML307/2_%E7%A1%AC%E4%BB%B6%E5%85%BC%E5%AE%B9%E6%80%A7%E6%89%8B%E5%86%8C_ML307%E7%B3%BB%E5%88%97%E9%80%82%E7%94%A8_V3.1.0.pdf#page=41)区分了模拟音频接口和播放功能。ML307R 的 PWM 输出和部分型号的语音合成播放都不能证明支持通话录音。暂未查到可确认适用于 ML307 或 UZ901 的通话下行内录 AT 命令。请勿跨厂商套用移远的录音命令。

## 410 的原生 QMI 条件

1. 在 Linux 上确认 [VoCat 的原生 QMI 通话适配](../internal/device/cellular_qmi_voice.go) 能访问当前设备的 VOICE 服务，并能通过同一设备的 UIM 服务核对当前卡的 ICCID。基带还需要注册蜂窝语音。数据联网、读卡或短信成功都无法证明支持语音。
2. [libqmi 的 VOICE 消息定义](https://github.com/linux-mobile-broadband/libqmi/blob/main/data/qmi-service-voice.json)中，`Get All Call Info` 返回带编号的通话列表，`Answer Call`、`End Call` 分别按编号接听与结束。只在确认唯一一通普通语音或 IP 语音来电、正在响铃且非会议时处理。详见[通话方向、状态和类型](https://github.com/linux-mobile-broadband/libqmi/blob/main/src/libqmi-glib/qmi-enums-voice.h)。无法读取通话列表时，不能据此确认有来电。
3. QMI VOICE 用于呼叫控制。部分 [Linux 平台的通话音频在 DSP 和编解码器之间直通](https://www.kernel.org/doc/html/latest/sound/soc/dpcm.html)，主机可能无法采集声音。必须另行提供通话下行的 ALSA 采集通道，当前没有 410 实机录音验收结果。

## 如何核实录音通道

1. **检查蜂窝语音。** 核实 SIM 已开通语音、当地网络可用且实际向模组投递来电。移远 EC20-CE 可参考 [IMS 应用说明](https://www.quectel.com/content/uploads/2024/02/Quectel_EC2xEG9xEG2x-GEM05_Series_IMS_Application_Note_V1.0-3.pdf#page=18) 查询 `AT+QCFG="ims"`。VoCat 的 VoWiFi 注册状态和模组自身的蜂窝语音状态分开判断。
2. **确认目标通话。** 接听前应核实设备、当前卡、来电方向及通话索引。见[移远 EC2x AT 手册第 7 章](https://forums.quectel.com/uploads/short-url/cBnrTmjnCg7OGnqRsk8dIpbHuVX.pdf#page=114)。`AT+CLCC` 中方向 1、状态 4、类型 0 表示正在响铃的语音来电。类型 1 可以是 LTE 数据会话。等待、保持、多方通话或身份不明时不要自动操作。
3. **核实模组内录。** 未指定音频输入时，支持内录的移远或 DJI 设备可尝试使用模组文件系统。`AT+QAUDRD=?` 应列出 WAV 编号 13 和下行选项 1，`AT+QAUDRD?` 应显示录音空闲。还需检查 `AT+QFLDS="UFS"` 的剩余空间，以及 `AT+QFLST=?`、`AT+QFDWL=?` 和 `AT+QFDEL=?` 分别对应的列出、下载和删除功能。能力查询通过仍需接通后验证。只录对方下行，检查文件长度、校验值与有效 WAV 数据。详见[移远录音命令](https://forums.quectel.com/uploads/short-url/cBnrTmjnCg7OGnqRsk8dIpbHuVX.pdf#page=246)和[文件接口](https://www.quectel.com/content/uploads/2024/02/Quectel_EC2xEG2xEG9xEM05_Series_FILE_Application_Note_V1.2-4.pdf#page=18)。
4. **核实专用音频输入。** Linux 需要 `arecord` 和实际接收模组通话下行的 ALSA 设备。在设备配置的「蜂窝通话下行音频输入（可选）」中填写该模组专用的 ALSA 设备名，按 8 kHz、16 位单声道采集。切勿用主机麦克风代替。移远部分版本支持 [USB 音频设备（UAC）](https://www.quectel.com/content/uploads/2021/03/Quectel_LTE_Standard_UAC_Application_Note_V1.0.pdf#page=11)。枚举出声卡还须确认固件能把通话声音送到它。不要照抄其他型号的 USB 配置或跨型号刷固件。
5. **用实际入呼验收。** 在「语音检测」核对来电网络确实为「基站直连」。接通后请对方说几秒测试语音并挂断，再检查该条记录能播放、时长合理、有对方声音。只有响铃、接听成功、生成文件或录到静音都不算验收通过。

## VoWiFi 和读卡器

所有能用 VoCat 完成软件 IMS 语音注册的设备均可尝试上述三种策略，包括 410、ZXIC 和使用 PC/SC 的读卡器。模组的蜂窝录音命令不影响这一通道。PC/SC 需要可访问的读卡器、支持鉴权的 SIM、互联网连接和运营商 WiFi Calling 服务，详见[读卡器适配](../internal/vowifi/pcsc_adapter.go)。

VoCat 从来电协商的媒体中取出对方声音。G.711 保存为 WAV，AMR 和 AMR-WB 保存为对应格式。当前浏览器不支持播放时可下载原件。

## 录音隐私

录音和来电记录保存在本机数据库，数据库备份也可能包含这些数据，应限制访问权限。开启在线转写后，VoCat 会将新来电的录音上传到 [Cloudflare Workers AI](https://developers.cloudflare.com/workers-ai/platform/data-usage/) 处理。请先告知来电方并确认允许上传。
