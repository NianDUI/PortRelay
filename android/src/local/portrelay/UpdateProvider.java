package local.portrelay;
import android.content.*;
import android.net.Uri;
import android.os.ParcelFileDescriptor;
import android.database.*;
import android.provider.OpenableColumns;
import java.io.*;

// Only the verified APK can be handed to the system installer.
public final class UpdateProvider extends ContentProvider {
 static final Uri URI=Uri.parse("content://local.portrelay.update/PortRelay.apk");
 static final String MIME="application/vnd.android.package-archive";
 static File apk(Context c){return new File(c.getFilesDir(),"updates/PortRelay-android-arm64.apk");}
 public boolean onCreate(){return true;}
 public String getType(Uri u){return URI.equals(u)?MIME:null;}
 public ParcelFileDescriptor openFile(Uri u,String mode)throws FileNotFoundException{
  if(!URI.equals(u)||!"r".equals(mode))throw new FileNotFoundException();
  return ParcelFileDescriptor.open(apk(getContext()),ParcelFileDescriptor.MODE_READ_ONLY);
 }
 public Cursor query(Uri u,String[] projection,String selection,String[] args,String order){
  if(!URI.equals(u))return null;
  MatrixCursor c=new MatrixCursor(new String[]{OpenableColumns.DISPLAY_NAME,OpenableColumns.SIZE});
  c.addRow(new Object[]{"PortRelay.apk",apk(getContext()).length()});return c;
 }
 public Uri insert(Uri u,ContentValues v){throw new UnsupportedOperationException();}
 public int update(Uri u,ContentValues v,String s,String[] a){throw new UnsupportedOperationException();}
 public int delete(Uri u,String s,String[] a){throw new UnsupportedOperationException();}
}
