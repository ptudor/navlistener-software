#include "observer_report.h"
#include "panel_control.h"
#include <assert.h>
#include <stdio.h>
#include <string.h>
int main(int argc, char **argv)
{
    assert(argc == 9);
    observer_report_t r = {.uptime_ms=1000000, .event_count=3, .event_ms=999000,
        .reason=8, .event_flags=1, .event_states=6,
        .environment={7,7,2550,4212,2500,5000,100000},
        .rtc={23,1789433627,998000}, .crypto={1000,1,{0,0,0x60,5},1,1,2},
        .manifest={.action=1, .uid_valid=1, .board_uid={0,3,16, 0x02,0,0,0,0,0,0,0,0,0,0,0,0,0,0,1}},
        .resources={1,1024,4194304,3,2,65536,3145728},
        .receiver={0x6f,0x4f,{6,2,1,1,0,0,1,0},15,2,1,999500,999600},
        .firmware="test-v1",
        .heater={.present=true, .state=0, .flags=3, .runs=1, .stop=1, .valid=0xff,
            .rh95_s=20000, .rh98_s=14460, .last_utc=1789400000, .start_ms=250000, .on_ms=95000,
            .recovery_ms=630000, .rh_before=9912, .rh_stop=430, .hdc_before=-150, .hdc_peak=7310,
            .hdc_end=1310, .mcp_before=-210, .mcp_peak=2475, .mcp_end=1150}};
    uint8_t actual[OBSERVER_REPORT_MAX], expected[OBSERVER_REPORT_MAX]; size_t count=0;
    FILE *f=fopen(argv[1],"r"); assert(f); unsigned byte;
    while (fscanf(f,"%2x",&byte)==1) { assert(count<sizeof expected); expected[count++]=byte; }
    fclose(f);
    assert(observer_report_encode(actual,sizeof actual,&r)==count);
    assert(!memcmp(actual,expected,count));
    const observer_report_t golden=r;
    observer_report_t boot=r;
    boot.boot=(report_boot_t){.present=true,.reset_reason=6,.fault_streak=3,.journal_boot=UINT64_C(0x0102030405060708)};
    const uint8_t boot_tail[]={31,0,11, 1,6,3, 1,2,3,4,5,6,7,8};
    assert(!observer_report_encode(actual,count+sizeof boot_tail-1,&boot));
    assert(observer_report_encode(actual,sizeof actual,&boot)==count+sizeof boot_tail);
    assert(!memcmp(actual,expected,count) && !memcmp(actual+count,boot_tail,sizeof boot_tail));
    // Without an HDC policy the heater component is omitted, not sent as zeros.
    observer_report_t absent=r; absent.heater.present=false;
    assert(observer_report_encode(actual,sizeof actual,&absent)==count-61 && !memcmp(actual,expected,count-61));
    report_timing_t timing={.present=true,.clock=1,.rtc_state=1,.rtc_control=0xc0,.flags=3,
        .tp_flags=3,.tp_ms=999500,.resolution_hz=80000000,.started_ms=1000,.rtc_minus_gnss_ticks=-80};
    for (unsigned i=0;i<2;i++) timing.channel[i]=(timing_channel_report_t){
        .flags=63,.period_ticks=80000080+i*80,.width_ticks=40000000,.min_ticks=80000000,.max_ticks=80000160,
        .captured=999,.physical=999,.span_ticks=UINT64_C(998)*(80000080+i*80),.span_intervals=998,.last_rise_ms=999600};
    f=fopen(argv[2],"r"); assert(f); size_t timing_count=0;
    while (fscanf(f,"%2x",&byte)==1) { assert(timing_count<sizeof expected); expected[timing_count++]=byte; }
    fclose(f);
    assert(observer_timing_encode(actual,sizeof actual,&timing,1000000)==timing_count);
    assert(!memcmp(actual,expected,timing_count));
    memset(actual,0xa5,sizeof actual);
    assert(!observer_timing_encode(actual,timing_count-1,&timing,1000000) && actual[0]==0xa5);
    memset(actual,0xa5,sizeof actual);
    assert(observer_report_encode(actual,count-1,&r)==0 && actual[0]==0xa5);
    report_policy_t p={0};
    assert(observer_report_due(&p,&r)==REPORT_BOOT); observer_report_sent(&p,&r);
    r.uptime_ms+=30000; r.environment.mcp_centi_c+=25;
    assert(!observer_report_due(&p,&r)); // no noisy small-change reporting
    r.uptime_ms+=30000; r.environment.mcp_centi_c+=25;
    assert(observer_report_due(&p,&r)==REPORT_CHANGE); // accumulated drift
    observer_report_sent(&p,&r); r.uptime_ms+=299999;
    assert(!observer_report_due(&p,&r)); r.uptime_ms++;
    assert(observer_report_due(&p,&r)==REPORT_CHECKIN);
    observer_report_sent(&p,&r); r.event_count++; r.uptime_ms+=4999;
    assert(!observer_report_due(&p,&r)); r.uptime_ms++;
    assert(observer_report_due(&p,&r)==REPORT_INTERFERENCE);
    observer_report_sent(&p,&r); r.uptime_ms+=60000; r.environment.valid&=~2;
    assert(observer_report_due(&p,&r)==REPORT_CHANGE); // unavailable is a change
    observer_report_sent(&p,&r); r.uptime_ms+=60000; r.environment.valid|=2;
    assert(observer_report_due(&p,&r)==REPORT_CHANGE); // recovery is a change
    observer_report_sent(&p,&r); r.uptime_ms+=60000; r.heater.rh95_s+=60;
    assert(!observer_report_due(&p,&r)); // dwell counters ride along with other reports
    r.heater.state=1; r.heater.runs=2;
    assert(observer_report_due(&p,&r)==REPORT_CHANGE); // heater start
    observer_report_sent(&p,&r); r.uptime_ms+=60000; r.heater.state=3;
    assert(observer_report_due(&p,&r)==REPORT_CHANGE); // heater off, recovering

    // The MAX board's barometer, thermocouple and motion tags follow the heater.
    observer_report_t m=golden;
    m.barometer=(report_barometer_t){.present=true,.state=2,.valid=1,.centi_c=2215,.pressure_pa=101325};
    m.thermocouple=(report_thermocouple_t){.present=true,.state=1,.valid=3,.flags=1,.config=3,
        .tc_centi_c=23456,.cj_centi_c=2437};
    m.motion=(report_motion_t){.present=true,.imu_state=1,.mag_state=1,.valid=7,.profile=0,.moving=1,
        .rate_decihz=500,.gyro_fs_dps=1000,.accel_fs_g=8,.accel={10,-20,4096},.gyro={3,-2,1},
        .imu_centi_c=2750,.packets=3000,.overflows=1,.rate_changes=4,.window_samples=900,
        .window_ms=30000,.accel_mean={410,-12,4075},.gyro_mean={2,-1,33},.accel_min_mg=980,
        .accel_max_mg=1530,.gyro_max_decidps=125,.imu_ms=999900,.mag={512,-205,922},
        .mag_offset={32808,32751,32771},.mag_ms=999800};
    m.humidity=(report_humidity_t){.present=true,.part=HUMIDITY_HDC2022};
    f=fopen(argv[3],"r"); assert(f); size_t max_count=0;
    while (fscanf(f,"%2x",&byte)==1) { assert(max_count<sizeof expected); expected[max_count++]=byte; }
    fclose(f);
    assert(observer_report_encode(actual,sizeof actual,&m)==max_count && !memcmp(actual,expected,max_count));
    // The fullest report, with a 32-character firmware version, fits the buffer.
    memset(m.firmware,'v',32); m.firmware[32]=0;
    assert(observer_report_encode(actual,sizeof actual,&m)==max_count+25);
    // Every board also carries tag 15; the MAX still fits.
    m.pressure=(report_pressure_t){.present=true,.part=PRESSURE_PART_NOT_LISTED};
    assert(observer_report_encode(actual,sizeof actual,&m)==max_count+25+5 && max_count+30<=OBSERVER_REPORT_MAX);
    m.pressure.present=false;
    memcpy(m.firmware,"test-v1",8);
    p=(report_policy_t){0}; observer_report_sent(&p,&m);
    m.uptime_ms+=60000; m.motion.accel_max_mg=4000; m.motion.packets+=6000; m.barometer.pressure_pa+=99;
    assert(!observer_report_due(&p,&m)); // motion extremes and small drift ride along
    m.barometer.pressure_pa+=1;
    assert(observer_report_due(&p,&m)==REPORT_CHANGE); // 1 hPa
    observer_report_sent(&p,&m); m.uptime_ms+=60000; m.thermocouple.tc_centi_c+=100;
    assert(observer_report_due(&p,&m)==REPORT_CHANGE); // 1 C at the probe
    observer_report_sent(&p,&m); m.uptime_ms+=60000; m.thermocouple.fault=1; m.thermocouple.valid=2;
    assert(observer_report_due(&p,&m)==REPORT_CHANGE); // an open thermocouple
    observer_report_sent(&p,&m); m.uptime_ms+=60000; m.motion.overflows++;
    assert(observer_report_due(&p,&m)==REPORT_CHANGE); // lost IMU samples
    observer_report_sent(&p,&m); m.uptime_ms+=60000; m.motion.valid&=~4;
    assert(observer_report_due(&p,&m)==REPORT_CHANGE); // the magnetometer stopped answering
    observer_report_sent(&p,&m); m.uptime_ms+=60000; m.motion.rate_changes++;
    assert(!observer_report_due(&p,&m)); // the counter rides along
    m.motion.moving=0;
    assert(observer_report_due(&p,&m)==REPORT_CHANGE); // the unit came to rest

    // The ZED/X20's barometer part and rail monitor tags follow the humidity sensor's.
    observer_report_t x=golden;
    x.humidity=(report_humidity_t){.present=true,.part=HUMIDITY_HDC2080};
    x.pressure=(report_pressure_t){.present=true,.part=PRESSURE_PART_BMP581};
    x.rails=(report_rails_t){.present=true,.state=1,.valid=7,.bus_mv={5008,3296,3304},
        .shunt_uv={12280,5000,-4000},.shunt_mohm={20,50,20}};
    f=fopen(argv[4],"r"); assert(f); size_t x20_count=0;
    while (fscanf(f,"%2x",&byte)==1) { assert(x20_count<sizeof expected); expected[x20_count++]=byte; }
    fclose(f);
    assert(observer_report_encode(actual,sizeof actual,&x)==x20_count && !memcmp(actual,expected,x20_count));
    // Tag 15 then tag 16, byte for byte: channel 3 carries a reverse current.
    static const uint8_t tail[]={0x0f,0,2, 1,3, 0x10,0,27, 1,1,7,
        0x13,0x90, 0,0,0x2f,0xf8, 0,20,  0x0c,0xe0, 0,0,0x13,0x88, 0,50,  0x0c,0xe8, 0xff,0xff,0xf0,0x60, 0,20};
    assert(!memcmp(actual+x20_count-sizeof tail,tail,sizeof tail));
    p=(report_policy_t){0}; observer_report_sent(&p,&x);
    x.uptime_ms+=60000; x.rails.bus_mv[0]-=49; x.rails.shunt_uv[0]+=480; // 24 mA more
    assert(!observer_report_due(&p,&x)); // small drift rides along
    x.rails.bus_mv[0]-=1;
    assert(observer_report_due(&p,&x)==REPORT_CHANGE); // 50 mV of sag on +5V
    observer_report_sent(&p,&x); x.uptime_ms+=60000; x.rails.shunt_uv[1]+=1250;
    assert(observer_report_due(&p,&x)==REPORT_CHANGE); // 25 mA more on 3V3_GNSS: an antenna change
    observer_report_sent(&p,&x); x.uptime_ms+=60000; x.rails.valid=0; x.rails.state=0;
    memset(x.rails.bus_mv,0,sizeof x.rails.bus_mv); memset(x.rails.shunt_uv,0,sizeof x.rails.shunt_uv);
    assert(observer_report_due(&p,&x)==REPORT_CHANGE); // the monitor stopped answering
    observer_report_sent(&p,&x); x.uptime_ms+=60000; x.pressure.part=PRESSURE_PART_CONFLICT;
    assert(observer_report_due(&p,&x)==REPORT_CHANGE);

    // The barometer part's values are the wire's. A BMP384 is its own part: it is sent as 5,
    // and a manifest corrected from the BMP388 to it is a change worth a report.
    _Static_assert(PRESSURE_PART_NOT_LISTED==0 && PRESSURE_PART_BMP388==1 && PRESSURE_PART_BMP580==2 &&
                   PRESSURE_PART_BMP581==3 && PRESSURE_PART_CONFLICT==4 && PRESSURE_PART_BMP384==5,
                   "tag 15 part values are on the wire; append, never renumber");
    observer_report_t neo=golden;
    neo.pressure=(report_pressure_t){.present=true,.part=PRESSURE_PART_BMP384};
    size_t neo_count=observer_report_encode(actual,sizeof actual,&neo), found=0;
    static const uint8_t bmp384[]={0x0f,0,2, 1,5};
    for (size_t i=0;i+sizeof bmp384<=neo_count;i++) found+=!memcmp(actual+i,bmp384,sizeof bmp384);
    assert(neo_count && found==1);
    p=(report_policy_t){0}; observer_report_sent(&p,&neo); neo.uptime_ms+=60000;
    assert(!observer_report_due(&p,&neo));
    neo.pressure.part=PRESSURE_PART_BMP388;
    assert(observer_report_due(&p,&neo)==REPORT_CHANGE);

    // The regulator tag (23) follows the rails: the X20 fixture with a throttled spreader.
    observer_report_t g=x; g.pressure.part=PRESSURE_PART_BMP581;
    g.rails.state=1; g.rails.valid=7;
    g.rails.bus_mv[0]=5008; g.rails.bus_mv[1]=3296; g.rails.bus_mv[2]=3304;
    g.rails.shunt_uv[0]=12280; g.rails.shunt_uv[1]=5000; g.rails.shunt_uv[2]=-4000;
    g.uptime_ms=golden.uptime_ms;
    g.regulator=(report_regulator_t){.present=true,.state=1,.valid=3,.level=2,.centi_c=9712,.peak_centi_c=9850,
        .tx_cap=52,.changes=2,.throttled_s=95,.throttle_centi_c=9500,.full_centi_c=10500,.release_centi_c=8500};
    f=fopen(argv[5],"r"); assert(f); size_t regulator_count=0;
    while (fscanf(f,"%2x",&byte)==1) { assert(regulator_count<sizeof expected); expected[regulator_count++]=byte; }
    fclose(f);
    assert(regulator_count==x20_count+26);
    assert(observer_report_encode(actual,sizeof actual,&g)==regulator_count && !memcmp(actual,expected,regulator_count));
    static const uint8_t regulator_tail[]={0x17,0,23, 1,1,3,2, 0x25,0xf0, 0x26,0x7a, 52, 0,0,0,2, 0,0,0,95,
        0x25,0x1c, 0x29,0x04, 0x21,0x34};
    assert(!memcmp(actual+regulator_count-sizeof regulator_tail,regulator_tail,sizeof regulator_tail));
    p=(report_policy_t){0}; observer_report_sent(&p,&g);
    g.uptime_ms+=60000; g.regulator.centi_c+=199; g.regulator.peak_centi_c=g.regulator.centi_c;
    g.regulator.throttled_s+=60;
    assert(!observer_report_due(&p,&g)); // under 2 C, and the counters ride along
    g.regulator.centi_c+=1;
    assert(observer_report_due(&p,&g)==REPORT_CHANGE); // 2 C at the spreader
    observer_report_sent(&p,&g); g.uptime_ms+=60000; g.regulator.level=3; g.regulator.tx_cap=44;
    g.regulator.changes++;
    assert(observer_report_due(&p,&g)==REPORT_CHANGE); // a throttle step
    observer_report_sent(&p,&g); g.uptime_ms+=60000; g.regulator.state=0; g.regulator.valid&=~1; g.regulator.centi_c=0;
    assert(observer_report_due(&p,&g)==REPORT_CHANGE); // the sensor stopped answering
    observer_report_sent(&p,&g); g.uptime_ms+=60000; g.regulator.peak_centi_c-=500;
    assert(!observer_report_due(&p,&g)); // the peak alone is not a change

    // The extra humidity sensors (tags 24 and 25) follow the regulator: the regulator fixture
    // with the P3's SHT35 and HIH8121 measured.
    observer_report_t h=g; h.uptime_ms=golden.uptime_ms;
    h.regulator=(report_regulator_t){.present=true,.state=1,.valid=3,.level=2,.centi_c=9712,.peak_centi_c=9850,
        .tx_cap=52,.changes=2,.throttled_s=95,.throttle_centi_c=9500,.full_centi_c=10500,.release_centi_c=8500};
    h.sht3x=(report_humidity_extra_t){.present=true,.state=1,.valid=1,.centi_c=2345,.centi_rh=4120};
    h.hih8121=(report_humidity_extra_t){.present=true,.state=1,.valid=1,.status=0,.centi_c=2310,.centi_rh=4375};
    f=fopen(argv[6],"r"); assert(f); size_t humidity_count=0;
    while (fscanf(f,"%2x",&byte)==1) { assert(humidity_count<sizeof expected); expected[humidity_count++]=byte; }
    fclose(f);
    assert(humidity_count==regulator_count+10+11);
    assert(observer_report_encode(actual,sizeof actual,&h)==humidity_count && !memcmp(actual,expected,humidity_count));
    static const uint8_t humidity_tail[]={0x18,0,7, 1,1,1, 0x09,0x29, 0x10,0x18,
        0x19,0,8, 1,1,1,0, 0x09,0x06, 0x11,0x17};
    assert(!memcmp(actual+humidity_count-sizeof humidity_tail,humidity_tail,sizeof humidity_tail));
    p=(report_policy_t){0}; observer_report_sent(&p,&h);
    h.uptime_ms+=60000; h.sht3x.centi_c+=49; h.hih8121.centi_rh+=199;
    assert(!observer_report_due(&p,&h)); // drift under 0.5 C and 2 %RH rides along
    h.sht3x.centi_c+=1;
    assert(observer_report_due(&p,&h)==REPORT_CHANGE);
    observer_report_sent(&p,&h); h.uptime_ms+=60000; h.hih8121.centi_rh+=200;
    assert(observer_report_due(&p,&h)==REPORT_CHANGE);
    observer_report_sent(&p,&h); h.uptime_ms+=60000;
    h.hih8121.valid=0; h.hih8121.status=1; h.hih8121.centi_c=0; h.hih8121.centi_rh=0;
    assert(observer_report_due(&p,&h)==REPORT_CHANGE); // a stale fetch
    observer_report_sent(&p,&h); h.uptime_ms+=60000; h.sht3x=(report_humidity_extra_t){.present=true};
    assert(observer_report_due(&p,&h)==REPORT_CHANGE); // the SHT35 stopped answering

    // The RTC's temperature (tag 26) closes an X20 report: the X20 fixture with its DS3231M
    // reading 24.25 C.
    observer_report_t k=g; k.uptime_ms=golden.uptime_ms; k.regulator=(report_regulator_t){0};
    k.rtc_temperature=(report_rtc_temperature_t){.present=true,.state=1,.valid=1,.centi_c=2425};
    f=fopen(argv[7],"r"); assert(f); size_t rtc_count=0;
    while (fscanf(f,"%2x",&byte)==1) { assert(rtc_count<sizeof expected); expected[rtc_count++]=byte; }
    fclose(f);
    assert(rtc_count==x20_count+8);
    assert(observer_report_encode(actual,sizeof actual,&k)==rtc_count && !memcmp(actual,expected,rtc_count));
    static const uint8_t rtc_tail[]={0x1a,0,5, 1,1,1, 0x09,0x79};
    assert(!memcmp(actual+rtc_count-sizeof rtc_tail,rtc_tail,sizeof rtc_tail));
    // Withheld or lost, the reading is zero on the wire.
    observer_report_t withheld=k; withheld.rtc_temperature=(report_rtc_temperature_t){.present=true,.state=1};
    assert(observer_report_encode(actual,sizeof actual,&withheld)==rtc_count);
    static const uint8_t withheld_tail[]={0x1a,0,5, 1,1,0, 0,0};
    assert(!memcmp(actual+rtc_count-sizeof withheld_tail,withheld_tail,sizeof withheld_tail));
    // The backup's verdict (tag 27) closes a report from a board whose RTC has been read: the
    // same report, its backup proven by the power loss of 2026-11-21 23:17 to 23:22 UTC.
    observer_report_t v=k;
    v.rtc_backup=(report_rtc_backup_t){.present=true,.state=2,.down_utc=1795303020,.up_utc=1795303320};
    f=fopen(argv[8],"r"); assert(f); size_t backup_count=0;
    while (fscanf(f,"%2x",&byte)==1) { assert(backup_count<sizeof expected); expected[backup_count++]=byte; }
    fclose(f);
    assert(backup_count==rtc_count+21);
    assert(observer_report_encode(actual,sizeof actual,&v)==backup_count && !memcmp(actual,expected,backup_count));
    assert(!observer_report_encode(actual,backup_count-1,&v)); // one byte short of the room it needs
    // Unproven and lost carry no loss; a board without an RTC sends no tag at all.
    v.rtc_backup=(report_rtc_backup_t){.present=true,.state=3};
    assert(observer_report_encode(actual,sizeof actual,&v)==backup_count);
    static const uint8_t lost_tail[]={0x1b,0,18, 1,3, 0,0,0,0,0,0,0,0, 0,0,0,0,0,0,0,0};
    assert(!memcmp(actual+backup_count-sizeof lost_tail,lost_tail,sizeof lost_tail));
    // A change of verdict is due as a change, as is a new proof replacing an old one.
    p=(report_policy_t){0}; observer_report_sent(&p,&v); v.uptime_ms+=60000;
    assert(!observer_report_due(&p,&v));
    v.rtc_backup.state=1;
    assert(observer_report_due(&p,&v)==REPORT_CHANGE);
    observer_report_sent(&p,&v); v.uptime_ms+=60000;
    v.rtc_backup=(report_rtc_backup_t){.present=true,.state=2,.down_utc=1795303020,.up_utc=1795303320};
    assert(observer_report_due(&p,&v)==REPORT_CHANGE);
    observer_report_sent(&p,&v); v.uptime_ms+=60000; v.rtc_backup.up_utc+=600;
    assert(observer_report_due(&p,&v)==REPORT_CHANGE);
    observer_report_sent(&p,&v); v.uptime_ms+=60000; v.rtc_backup=(report_rtc_backup_t){0};
    assert(observer_report_due(&p,&v)==REPORT_CHANGE && observer_report_encode(actual,sizeof actual,&v)==rtc_count);
    p=(report_policy_t){0}; observer_report_sent(&p,&k);
    k.uptime_ms+=60000; k.rtc_temperature.centi_c+=25;
    assert(!observer_report_due(&p,&k)); // one 0.25 C step rides along
    k.rtc_temperature.centi_c+=25;
    assert(observer_report_due(&p,&k)==REPORT_CHANGE); // 0.5 C
    observer_report_sent(&p,&k); k.uptime_ms+=60000; k.rtc_temperature.valid=0; k.rtc_temperature.centi_c=0;
    assert(observer_report_due(&p,&k)==REPORT_CHANGE); // withheld as the power-on default
    observer_report_sent(&p,&k); k.uptime_ms+=60000; k.rtc_temperature.state=0;
    assert(observer_report_due(&p,&k)==REPORT_CHANGE); // the RTC stopped answering
    assert(panel_pwm_off_ticks(50)==512 && panel_pwm_off_ticks(20)==819 && panel_pwm_off_ticks(10)==922);
    assert(panel_pwm_off_ticks(100)==0 && panel_pwm_off_ticks(0)==1024);
    assert(panel_next_brightness(20)==10 && panel_next_brightness(10)==50 && panel_next_brightness(50)==20);
    // Trimmer: 0 V is the dimmest setting, full travel is 100%, an open wiper is invalid.
    assert(panel_trimmer_percent(0,3000)==1 && panel_trimmer_percent(1250,3000)==51);
    assert(panel_trimmer_percent(2500,3000)==100 && panel_trimmer_percent(2860,3000)==100);
    assert(!panel_trimmer_percent(3000,3000) && !panel_trimmer_percent(3300,3000) && !panel_trimmer_percent(-1,3000));
    panel_brightness_t lamp;
    panel_brightness_boot(&lamp,20,0,70);          // first boot with a trimmer: it sets the level
    assert(lamp.percent==70 && lamp.reference==70);
    panel_brightness_boot(&lamp,50,70,72);         // unmoved within the deadband: saved preset stands
    assert(lamp.percent==50 && lamp.reference==72);
    panel_brightness_boot(&lamp,50,70,30);         // moved while off: the trimmer wins
    assert(lamp.percent==30 && lamp.reference==30);
    panel_brightness_boot(&lamp,50,70,0);          // open wiper: saved setting and reference stand
    assert(lamp.percent==50 && lamp.reference==70);
    assert(!panel_brightness_trimmer(&lamp,0) && lamp.percent==50);
    assert(!panel_brightness_trimmer(&lamp,73) && lamp.percent==50);  // jitter inside the deadband
    assert(panel_brightness_trimmer(&lamp,74) && lamp.percent==74 && lamp.reference==74);
    panel_brightness_preset(&lamp,74);             // a press (74 -> 20) wins until the trimmer moves again
    assert(lamp.percent==20 && lamp.reference==74);
    assert(!panel_brightness_trimmer(&lamp,76) && lamp.percent==20);
    assert(panel_brightness_trimmer(&lamp,40) && lamp.percent==40);
    panel_brightness_preset(&lamp,0);              // a press with the trimmer unreadable keeps its reference
    assert(lamp.percent==20 && lamp.reference==40);
    lamp=(panel_brightness_t){.percent=20};        // the trimmer becomes readable after an open wiper
    assert(panel_brightness_trimmer(&lamp,60) && lamp.percent==60 && lamp.reference==60);
    panel_button_t button={0};
    assert(!panel_button_short_press(&button,true,200));
    assert(!panel_button_short_press(&button,false,80));
    assert(panel_button_short_press(&button,false,20));
    assert(!panel_button_short_press(&button,false,200));
    for (int i=0;i<400;i++) assert(!panel_button_short_press(&button,true,20));
    assert(!panel_button_short_press(&button,false,100)); // eight-second reset hold never dims
    assert(!panel_button_short_press(&button,true,20));
    assert(!panel_button_short_press(&button,false,100)); // short contact noise
    const unsigned presses[] = {500, 1500, 2000, 3000, 3020, 7900, 8000};
    for (unsigned i = 0; i < sizeof presses / sizeof presses[0]; i++) {
        button = (panel_button_t){0};
        unsigned remaining = presses[i];
        while (remaining) {
            unsigned step = remaining < 20 ? remaining : 20;
            assert(!panel_button_short_press(&button, true, step));
            remaining -= step;
        }
        assert(!panel_button_short_press(&button, false, 80));
        assert(panel_button_short_press(&button, false, 20) == (presses[i] <= 3000));
        assert(!panel_button_short_press(&button, false, 100));
    }
    puts("observer report golden/cadence tests passed");
}
