package local.portrelay;
import android.app.*;
import android.content.Intent;
import android.os.IBinder;
import java.io.*;
import java.nio.file.Files;

public class Relay extends Service {
 static volatile Process core;
 // All lifecycle callbacks and core restarts run on the main thread.
 // The child starts in read-only mode and consumes these bytes in order,
 // even before its HTTP listener or the Activity's WebView is ready.
 private static boolean foreground;
 static void visibility(boolean visible){
  foreground=visible;
  Process p=core;
  if(p==null)return;
  OutputStream pipe=p.getOutputStream();
  try{
   pipe.write(visible?1:0);
   pipe.flush();
  }catch(IOException failed){
   try{pipe.close();}catch(IOException ignored){}
  }
 }
 static volatile String failure;
 android.os.FileObserver observer;
 NetworkMonitor networks;
 public IBinder onBind(Intent i){return null;}
 public int onStartCommand(Intent intent,int flags,int start){
  if(intent!=null&&"stop".equals(intent.getAction())){stopSelf();return START_NOT_STICKY;}
  startForeground(1,notification());
  if(observer==null){
   observer=new android.os.FileObserver(getFilesDir().getPath(),android.os.FileObserver.MOVED_TO|android.os.FileObserver.DELETE){
    public void onEvent(int event,String name){
     if("client.json.paused".equals(name))new android.os.Handler(getMainLooper()).post(()->{
      if(observer!=null)getSystemService(NotificationManager.class).notify(1,notification());
     });
    }
   };
   observer.startWatching();
  }
  if(core==null||!core.isAlive())startCore();
  return START_STICKY;
 }
 private void startCore(){
   try{
    failure=null;
    File dir=getFilesDir(),cfg=new File(dir,"client.json");
    if(!cfg.exists())try(InputStream in=getAssets().open("client.json")){Files.copy(in,cfg.toPath());}
    File exe=new File(getApplicationInfo().nativeLibraryDir,"libportrelay.so");
    ProcessBuilder builder=new ProcessBuilder(exe.getPath(),cfg.getPath()).directory(dir).redirectErrorStream(true).redirectOutput(new File(dir,"client.log"));
    builder.environment().put("PORTRELAY_MODEL",android.os.Build.MODEL);
    File routes=new File(dir,"networks-local.json");
    if(networks==null)networks=new NetworkMonitor(this,routes);
    builder.environment().put("PORTRELAY_NETWORKS",routes.getPath());
    builder.environment().put("PORTRELAY_POWER",new File(dir,"power-local.json").getPath());
    builder.environment().put("PORTRELAY_MANAGED","1");
    builder.environment().put("PORTRELAY_VISIBILITY_PIPE","1");
    Process p=builder.start();
    core=p;
    visibility(foreground);
    new Thread(()->{
     try{
      int code=p.waitFor();
      new android.os.Handler(getMainLooper()).post(()->{
       if(core!=p)return;
       core=null;
       if(code==75){startCore();return;}
       failure="核心已退出 ("+code+")";stopSelf();
      });
     }
     catch(InterruptedException e){Thread.currentThread().interrupt();}
    }).start();
   }catch(IOException e){failure=e.getMessage();stopSelf();}
 }
 private Notification notification(){
  NotificationManager mgr=getSystemService(NotificationManager.class);
  mgr.createNotificationChannel(new NotificationChannel("relay","端口转发",NotificationManager.IMPORTANCE_LOW));
  int options=PendingIntent.FLAG_IMMUTABLE|PendingIntent.FLAG_UPDATE_CURRENT;
  PendingIntent open=PendingIntent.getActivity(this,1,new Intent(this,Main.class),options);
  PendingIntent stop=PendingIntent.getService(this,2,new Intent(this,Relay.class).setAction("stop"),options);
  return new Notification.Builder(this,"relay").setContentTitle("PortRelay").setContentText(new File(getFilesDir(),"client.json.paused").exists()?"转发已关闭 · 管理页可用":"本机端口转发运行中").setContentIntent(open).setSmallIcon(R.drawable.relay_status).addAction(android.R.drawable.ic_delete,"退出服务",stop).build();
 }
 public void onDestroy(){if(networks!=null){networks.close();networks=null;}if(observer!=null){observer.stopWatching();observer=null;}Process p=core;core=null;if(p!=null)p.destroy();super.onDestroy();}
}
