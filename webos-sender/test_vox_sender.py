#!/usr/bin/env python3
import json
import os
import socket
import struct
import tempfile
import unittest

from vox_sender import (
    CHUNK_PCM_LEN,
    FLAG_LOW_LATENCY,
    FLAG_MUTED,
    FLAG_SESSION_RESET,
    MAGIC_SACK,
    MAGIC_SAK2,
    MAGIC_SYN3,
    MAGIC_TVAP,
    PACKET_TOTAL_LEN,
    TVAP_STATUS_CLAMPED,
    TVAP_STATUS_OK,
    TVAP_STATUS_UNSUPPORTED,
    AlsaSpkDelayController,
    TvDelayActuator,
    VoxAudioSender,
    calc_rms,
    calc_station_volume_pct,
)


class TestVoxAudioSenderV3(unittest.TestCase):
    def setUp(self):
        self.sender = VoxAudioSender(conf_path="/nonexistent")

    def test_bluetooth_output_switch(self):
        def notify(output):
            return self.sender.handle_sound_output({
                "returnValue": True, "settings": {"soundOutput": output},
            })

        for output in ("bt_soundbar", "tv_speaker_bluetooth", "tv_speaker_bt_surround"):
            self.assertTrue(notify(output))
            self.assertTrue(self.sender.bluetooth_output)
            self.assertFalse(self.sender.handle_sound_output({"returnValue": False}))
            self.assertTrue(self.sender.bluetooth_output)
            self.assertTrue(notify("tv_speaker"))
            self.assertFalse(self.sender.bluetooth_output)

    def test_volume_mapping(self):
        # Phase 4 spec: TV=12 -> 80% (level 8), TV=15+ -> 100%, no cap at 6!
        expected = {
            0: 0,
            1: 7,
            4: 27,
            6: 40,
            8: 53,
            9: 60,
            10: 67,
            11: 73,
            12: 80,
            13: 87,
            15: 100,
            20: 100,
        }
        for tv, pct in expected.items():
            self.assertEqual(calc_station_volume_pct(tv, False), pct, f"TV={tv}")
        # Mute override
        self.assertEqual(calc_station_volume_pct(12, True), 0)
        self.assertEqual(calc_station_volume_pct(6, True), 0)

    def test_syn3_packet_structure_no_ipv4_frag(self):
        self.assertLess(PACKET_TOTAL_LEN + 28, 1500)  # IPv4+UDP < MTU 1500
        self.assertEqual(PACKET_TOTAL_LEN, 980)
        dummy_pcm = b"\x01\x02" * (CHUNK_PCM_LEN // 2)
        self.sender.tv_volume = 12
        self.sender.station_volume_pct = 80
        self.sender.is_muted = False

        pkt = self.sender.build_syn3_packet(77, 77 * 240, 123456, dummy_pcm, session_reset=True)
        self.assertEqual(len(pkt), 980)
        magic, seq, sidx, ts, tv_v, st_pct, flags, fms2 = struct.unpack(">IIIIBBBB", pkt[:20])
        self.assertEqual(magic, MAGIC_SYN3)
        self.assertEqual(seq, 77)
        self.assertEqual(sidx, 77 * 240)
        self.assertEqual(ts, 123456)
        self.assertEqual(tv_v, 12)
        self.assertEqual(st_pct, 80)
        self.assertEqual(flags, FLAG_SESSION_RESET)
        self.assertEqual(fms2, 10)  # 5.0 ms * 2
        self.assertEqual(pkt[20:], dummy_pcm)

    def test_sak2_and_legacy_sack_unsigned_conf(self):
        # Legacy SACK with unsigned confidence > 32767 would have been negative with old 'h'!
        sack_bytes = struct.pack(">IHHhH", MAGIC_SACK, 0, 65, -25, 950)
        self.assertTrue(self.sender.parse_telemetry_packet(sack_bytes))
        self.assertEqual(self.sender.live_station_delay_ms, 65)
        self.assertAlmostEqual(self.sender.live_acoustic_err_ms, -2.5)
        self.assertAlmostEqual(self.sender.live_confidence, 0.95)

        # SAK2 18 bytes
        sak2_bytes = struct.pack(">IBBHHHhHBB", MAGIC_SAK2, 3, 3, 15, 55, 125, -15, 980, 0, 0)
        self.assertTrue(self.sender.parse_telemetry_packet(sak2_bytes))
        self.assertEqual(self.sender.live_state, 3)
        self.assertEqual(self.sender.live_station_delay_ms, 55)
        self.assertAlmostEqual(self.sender.live_ltv_ms, 12.5)
        self.assertAlmostEqual(self.sender.live_acoustic_err_ms, -1.5)
        self.assertAlmostEqual(self.sender.live_confidence, 0.98)

    def test_mute_burst_sends_5_packets(self):
        sent = []

        class DummySock:
            def sendto(self, data, addr):
                sent.append((data, addr))

        sender = VoxAudioSender(station_ip="127.0.0.1", station_port=12345, conf_path="/nonexistent")
        sender.sock = DummySock()
        next_seq = sender.send_mute_burst(10, 2400, count=5)
        self.assertEqual(next_seq, 15)
        self.assertEqual(len(sent), 5)

        received = []
        for data, addr in sent:
            self.assertEqual(addr, ("127.0.0.1", 12345))
            magic, seq, _, _, _, st_pct, flags, _ = struct.unpack(">IIIIBBBB", data[:20])
            self.assertEqual(magic, MAGIC_SYN3)
            self.assertEqual(st_pct, 0)
            self.assertTrue(flags & FLAG_MUTED)
            received.append(seq)
        self.assertEqual(received, [10, 11, 12, 13, 14])

    def test_tv_delay_actuator_mocks_and_restore(self):
        state = {"avSyncSpeaker": "0"}

        def mock_runner(args):
            if "getSystemSettings" in args[3]:
                return 0, json.dumps({"returnValue": True, "settings": {"avSyncSpeaker": state["avSyncSpeaker"]}})
            if "setSystemSettings" in args[3]:
                payload = json.loads(args[4])
                state["avSyncSpeaker"] = payload["settings"]["avSyncSpeaker"]
                return 0, json.dumps({"returnValue": True})
            return 1, ""

        with tempfile.TemporaryDirectory() as td:
            orig_f = os.path.join(td, "orig")
            act = TvDelayActuator(enabled=True, max_ms=40, orig_file=orig_f, runner=mock_runner)
            self.assertEqual(act.orig_delay_ms, 0)

            applied, status = act.set(25)
            self.assertEqual((applied, status), (25, TVAP_STATUS_OK))
            self.assertEqual(state["avSyncSpeaker"], "25")

            applied, status = act.set(60)
            self.assertEqual((applied, status), (40, TVAP_STATUS_CLAMPED))

            act.restore()
            self.assertEqual(state["avSyncSpeaker"], "0")
            self.assertFalse(os.path.exists(orig_f))

            disabled = TvDelayActuator(enabled=False, runner=mock_runner)
            self.assertEqual(disabled.set(20), (0, TVAP_STATUS_UNSUPPORTED))

    def test_calc_rms(self):
        self.assertEqual(calc_rms(b"\x00" * CHUNK_PCM_LEN), 0)
        tone = struct.pack("<h", 1200) * (CHUNK_PCM_LEN // 2)
        self.assertAlmostEqual(calc_rms(tone), 1200, delta=20)

    def test_audio_activity_is_recorded_during_screen_saver(self):
        self.sender.handle_power_state("Screen Saver")
        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, "activity")
            self.sender.record_audio_activity(0, 10, path)
            self.assertFalse(os.path.exists(path))
            self.sender.record_audio_activity(300, 11, path)
            self.assertTrue(os.path.exists(path))
            self.sender.handle_power_state("Active Standby")
            os.unlink(path)
            self.sender.record_audio_activity(300, 20, path)
            self.assertFalse(os.path.exists(path))

    def test_panel_power_does_not_stop_playing_media(self):
        for state in ("Screen Saver", "Screen Off"):
            self.sender.handle_power_state(state)
            self.assertTrue(self.sender.tv_active)
        self.sender.handle_power_state("Active Standby")
        self.assertFalse(self.sender.tv_active)
        self.sender.handle_power_state("Active")
        self.assertTrue(self.sender.tv_active)

    def test_foreground_app_low_latency_and_session_reset(self):
        dummy_pcm = b"\x01\x02" * (CHUNK_PCM_LEN // 2)
        # Initial app: YouTube -> no session_reset yet, low_latency=False
        self.assertTrue(self.sender.handle_foreground_app_event("youtube.leanback.v4"))
        self.assertFalse(self.sender.low_latency_mode)
        self.assertFalse(self.sender.pending_session_reset)
        pkt_yt = self.sender.build_syn3_packet(1, 240, 1000, dummy_pcm)
        self.assertEqual(pkt_yt[18] & FLAG_LOW_LATENCY, 0)

        # Switch to HDMI2 (PS5) -> low_latency=True AND pending_session_reset=True
        self.assertTrue(self.sender.handle_foreground_app_event("com.webos.app.hdmi2"))
        self.assertTrue(self.sender.low_latency_mode)
        self.assertTrue(self.sender.pending_session_reset)
        pkt_hdmi = self.sender.build_syn3_packet(2, 480, 1005, dummy_pcm, session_reset=True)
        self.assertEqual(pkt_hdmi[18] & FLAG_LOW_LATENCY, FLAG_LOW_LATENCY)
        self.assertEqual(pkt_hdmi[18] & FLAG_SESSION_RESET, FLAG_SESSION_RESET)

        # Duplicate event for same app does not re-trigger reset
        self.sender.pending_session_reset = False
        self.assertFalse(self.sender.handle_foreground_app_event("com.webos.app.hdmi2"))
        self.assertFalse(self.sender.pending_session_reset)

        # Switch to Spotify -> low_latency=False AND pending_session_reset=True
        self.assertTrue(self.sender.handle_foreground_app_event("spotify-beehive"))
        self.assertFalse(self.sender.low_latency_mode)
        self.assertTrue(self.sender.pending_session_reset)
        pkt_sp = self.sender.build_syn3_packet(3, 720, 1010, dummy_pcm)
        self.assertEqual(pkt_sp[18] & FLAG_LOW_LATENCY, 0)

    def test_dual_tid_redundancy_skips_session_reset(self):
        events = []

        class TrackingSock:
            def __init__(self):
                self.tos = 0xB8

            def setsockopt(self, level, opt, val):
                self.tos = val

            def sendto(self, data, addr):
                events.append((self.tos, data, addr))

        sender = VoxAudioSender(station_ip="127.0.0.1", station_port=12345, conf_path="/nonexistent")
        sender.sock = TrackingSock()
        sender.send_audio_packet(b"reset_pkt", session_reset=True)
        sender.send_audio_packet(b"normal_pkt", session_reset=False)
        self.assertEqual(
            events,
            [
                (0xB8, b"reset_pkt", ("127.0.0.1", 12345)),
                (0xB8, b"normal_pkt", ("127.0.0.1", 12345)),
                (0x80, b"normal_pkt", ("127.0.0.1", 12345)),
            ],
        )
        self.assertEqual(sender.sock.tos, 0xB8)

    def test_dual_tid_uses_dedicated_secondary_socket_without_setsockopt(self):
        events = []

        class DedicatedSock:
            def __init__(self, tag):
                self.tag = tag

            def setsockopt(self, *args):
                raise AssertionError("setsockopt must not be called when sock_be is configured")

            def sendto(self, data, addr):
                events.append((self.tag, data, addr))

        sender = VoxAudioSender(station_ip="127.0.0.1", station_port=12345, conf_path="/nonexistent")
        sender.sock = DedicatedSock("vo")
        sender.sock_be = DedicatedSock("be")
        sender.send_audio_packet(b"p1", session_reset=False)
        self.assertEqual(events, [("vo", b"p1", ("127.0.0.1", 12345)), ("be", b"p1", ("127.0.0.1", 12345))])

    def test_bt_atmos_and_log_trim(self):
        self.assertTrue(self.sender.handle_sound_output({"returnValue": True, "settings": {"soundOutput": "bt_atmos"}}))
        self.assertTrue(self.sender.bluetooth_output)
        with tempfile.TemporaryFile(mode="w+b") as tf:
            tf.write(b"x" * 2048)
            tf.flush()
            self.assertTrue(VoxAudioSender.trim_log_fd_if_needed(tf.fileno(), max_bytes=1024))
            self.assertEqual(os.fstat(tf.fileno()).st_size, 0)

    def test_station_ip_from_config_and_cli_override(self):
        with tempfile.NamedTemporaryFile("w", delete=False) as tf:
            tf.write("station_ip = 192.168.68.105\nstation_port = 12346\n")
            conf_path = tf.name
        try:
            s_cfg = VoxAudioSender(conf_path=conf_path)
            self.assertEqual(s_cfg.station_ip, "192.168.68.105")
            self.assertEqual(s_cfg.station_port, 12346)
            s_cli = VoxAudioSender(station_ip="10.0.0.5", station_port=12345, conf_path=conf_path)
            self.assertEqual(s_cli.station_ip, "10.0.0.5")
            self.assertEqual(s_cli.station_port, 12345)
        finally:
            os.unlink(conf_path)

    def test_sound_output_change_triggers_session_reset(self):
        # Initial soundOutput discovery must not force an extra session reset
        self.assertTrue(self.sender.handle_sound_output({
            "returnValue": True, "settings": {"soundOutput": "tv_speaker"},
        }))
        self.assertFalse(self.sender.pending_session_reset)
        # Switching to TV Speakers + Optical changes latency (~53 -> ~135 ms) -> must trigger reset
        self.assertTrue(self.sender.handle_sound_output({
            "returnValue": True, "settings": {"soundOutput": "tv_external_speaker"},
        }))
        self.assertTrue(self.sender.pending_session_reset)

    def test_optical_spk_delay_controller_applies_and_resets(self):
        writes = []
        ctrl = AlsaSpkDelayController(optical_delay_ms=74, writer=lambda ms: (writes.append(ms) or True))
        sender = VoxAudioSender(conf_path="/nonexistent")
        sender.spk_delay_ctrl = ctrl

        # TV Speakers + Optical -> applies 74 ms hardware DSP delay to TV speakers
        sender.handle_sound_output({"returnValue": True, "settings": {"soundOutput": "tv_external_speaker"}})
        self.assertEqual(writes, [74])
        # Switching back to bare TV speakers -> restores 0 ms
        sender.handle_sound_output({"returnValue": True, "settings": {"soundOutput": "tv_speaker"}})
        self.assertEqual(writes, [74, 0])
        # Disabled controller (0 ms) -> never touches hardware
        writes_off = []
        ctrl_off = AlsaSpkDelayController(optical_delay_ms=0, writer=lambda ms: (writes_off.append(ms) or True))
        self.assertFalse(ctrl_off.sync_for_output("tv_external_speaker", force=True))
        self.assertEqual(writes_off, [])

    def test_optical_spk_delay_watchdog_restores_audiod_overwrite(self):
        hw_state = {"in": 64, "spk": 74}
        writes = []

        def fake_reader():
            return hw_state["in"], hw_state["spk"]

        def fake_writer(ms):
            writes.append((hw_state["in"], ms))
            hw_state["spk"] = ms
            return True

        ctrl = AlsaSpkDelayController(optical_delay_ms=74, writer=fake_writer, reader=fake_reader)
        # Already at 74 ms -> no-op
        self.assertFalse(ctrl.ensure_for_output("tv_external_speaker"))
        self.assertEqual(writes, [])
        # audiod overwrites SPK delay to 60 ms mid-YouTube video -> restored to 74 ms
        hw_state["spk"] = 60
        self.assertTrue(ctrl.ensure_for_output("tv_external_speaker"))
        self.assertEqual(writes, [(64, 74)])
        self.assertEqual(hw_state["spk"], 74)
        # Bare TV speakers -> watchdog does not interfere with audiod
        hw_state["spk"] = 60
        self.assertFalse(ctrl.ensure_for_output("tv_speaker"))
        self.assertEqual(writes, [(64, 74)])

    def test_dual_tid_backoff_on_tx_errors(self):
        sender = VoxAudioSender(conf_path="/nonexistent")
        primary_calls = []
        dup_calls = []

        class FakePrimary:
            def sendto(self, pkt, dst):
                primary_calls.append(len(pkt))

        class FailingDup:
            def sendto(self, pkt, dst):
                dup_calls.append(len(pkt))
                if len(dup_calls) <= 3:
                    raise OSError(105, "No buffer space available")

        sender.sock = FakePrimary()
        sender.sock_be = FailingDup()
        pkt = b"SYN3" + b"\x00" * 16
        # First 3 packets trigger 3 ENOBUFS errors on dup -> backs off dual_tid for 30s
        for _ in range(6):
            sender.send_audio_packet(pkt)
        self.assertEqual(len(primary_calls), 6)
        self.assertEqual(len(dup_calls), 3)
        self.assertEqual(sender.tx_errors, 3)
        self.assertEqual(sender.last_tx_errno, 105)


if __name__ == "__main__":
    unittest.main()
