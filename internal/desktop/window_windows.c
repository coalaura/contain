#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <windowsx.h>

typedef struct { int kind, down, buttons, x, y; unsigned int key; } input_event;
enum { QUIT=1, EXPOSE, KEYBOARD, POINTER, FOCUS_LOST, CAPTURE_LOST };

static HWND window;
static BITMAPINFO bitmap;
static HCURSOR cursor;
static unsigned int keys[512];
static int repaint, buttons, wheel, altgr;

// One dispatch can produce multiple characters or wheel ticks. Drain
// these before fetching the next message. Preserve synchronous messages
// sent by Windows outside DispatchMessage (focus and capture changes).
static input_event events[576];
static int head, tail;

static void emit(input_event event) {
    if (tail < (int)ARRAYSIZE(events)) events[tail++] = event;
}

static unsigned int keysym(UINT vk, LPARAM code) {
    switch (vk) {
    case VK_BACK: return 0xff08;
    case VK_TAB: return 0xff09;
    case VK_RETURN: return (code & (1<<24)) ? 0xff8d : 0xff0d;
    case VK_ESCAPE: return 0xff1b;
    case VK_HOME: return 0xff50;
    case VK_LEFT: return 0xff51;
    case VK_UP: return 0xff52;
    case VK_RIGHT: return 0xff53;
    case VK_DOWN: return 0xff54;
    case VK_PRIOR: return 0xff55;
    case VK_NEXT: return 0xff56;
    case VK_END: return 0xff57;
    case VK_INSERT: return 0xff63;
    case VK_DELETE: return 0xffff;
    case VK_SHIFT: return ((code >> 16) & 255) == 0x36 ? 0xffe2 : 0xffe1;
    case VK_CONTROL: return (code & (1<<24)) ? 0xffe4 : 0xffe3;
    case VK_CAPITAL: return 0xffe5;
    case VK_MENU: return (code & (1<<24)) ? 0xffea : 0xffe9;
    case VK_NUMLOCK: return 0xff7f;
    case VK_SCROLL: return 0xff14;
    case VK_PAUSE: return 0xff13;
    case VK_APPS: return 0xff67;
    case VK_LWIN: return 0xffeb;
    case VK_RWIN: return 0xffec;
    }
    if (vk >= VK_F1 && vk <= VK_F24) return 0xffbe + vk - VK_F1;
    BYTE state[256];
    WCHAR text[16];
    if (!GetKeyboardState(state)) return 0;
    // Keep AltGr for translation only. Ordinary shortcuts need the
    // printable keysym alongside their separately forwarded modifiers.
    if (!altgr) {
        state[VK_CONTROL] = state[VK_LCONTROL] = state[VK_RCONTROL] = 0;
        state[VK_MENU] = state[VK_LMENU] = state[VK_RMENU] = 0;
    }
    int n = ToUnicode(vk, (code>>16)&255, state, text, ARRAYSIZE(text), 0);
    // A dead key stays in the layout's composition buffer.
    unsigned int last = 0;
    for (int i = 0; i < n; i++) {
        unsigned int ch = text[i];
        if (ch >= 0xd800 && ch <= 0xdbff && i+1 < n &&
            text[i+1] >= 0xdc00 && text[i+1] <= 0xdfff) {
            ch = 0x10000 + ((ch-0xd800)<<10) + text[++i]-0xdc00;
        }
        if (ch < 32 || (ch >= 0xd800 && ch <= 0xdfff)) continue;
        if (last) {
            emit((input_event){.kind=KEYBOARD, .key=last, .down=1});
            emit((input_event){.kind=KEYBOARD, .key=last});
        }
        last = ch <= 255 ? ch : 0x01000000u | ch;
    }
    return last;
}

// Windows precedes AltGr with a synthetic left Ctrl at the same timestamp.
// Sending that Ctrl to the guest turns text such as AltGr+Q into a shortcut.
static int synthetic_ctrl(MSG *msg) {
    if (msg->wParam != VK_CONTROL || (msg->lParam & (1<<24)) ||
        (msg->message != WM_KEYDOWN && msg->message != WM_SYSKEYDOWN)) return 0;
    MSG next;
    return PeekMessageW(&next, NULL, WM_KEYFIRST, WM_KEYLAST, PM_NOREMOVE) &&
           (next.message == WM_KEYDOWN || next.message == WM_SYSKEYDOWN) &&
           next.wParam == VK_MENU && (next.lParam & (1<<24)) && next.time == msg->time;
}

static void cancel_drag(HWND hwnd) {
    if (!buttons) return;
    buttons = 0;
    if (GetCapture() == hwnd) ReleaseCapture();
    emit((input_event){.kind=CAPTURE_LOST});
}

static LRESULT CALLBACK procedure(HWND hwnd, UINT msg, WPARAM w, LPARAM l) {
    switch (msg) {
    case WM_GETMINMAXINFO: {
        MINMAXINFO *limits = (MINMAXINFO *)l;
        RECT minSize = {0,0,640,400};
        AdjustWindowRect(&minSize, WS_OVERLAPPEDWINDOW, FALSE);
        limits->ptMinTrackSize = (POINT){minSize.right-minSize.left,minSize.bottom-minSize.top};
        return 0;
    }
    case WM_DPICHANGED: {
        RECT *r = (RECT *)l;
        SetWindowPos(hwnd,NULL,r->left,r->top,r->right-r->left,r->bottom-r->top,
                     SWP_NOZORDER | SWP_NOACTIVATE);
        return 0;
    }
    case WM_SIZE: repaint=1; return 0;
    case WM_SETCURSOR:
        if (LOWORD(l) == HTCLIENT) {
            SetCursor(cursor);
            return TRUE;
        }
        break;
    case WM_ERASEBKGND: return 1;
    case WM_PAINT:
        ValidateRect(hwnd, NULL);
        repaint = 1;
        return 0;
    case WM_DESTROY: PostQuitMessage(0); return 0;
    case WM_CAPTURECHANGED: case WM_CANCELMODE:
        cancel_drag(hwnd);
        return 0;
    case WM_KILLFOCUS:
        cancel_drag(hwnd);
        ZeroMemory(keys, sizeof(keys));
        wheel = altgr = 0;
        emit((input_event){.kind=FOCUS_LOST});
        return 0;
    case WM_KEYDOWN: case WM_SYSKEYDOWN:
    case WM_KEYUP: case WM_SYSKEYUP: {
        if (w >= 256 || (msg == WM_SYSKEYDOWN && w == VK_F4))
            return DefWindowProcW(hwnd, msg, w, l);
        int down = msg == WM_KEYDOWN || msg == WM_SYSKEYDOWN;
        if (w == VK_MENU && (l & (1<<24)) && altgr) {
            if (!down) altgr = 0;
            return 0;
        }
        // Scan code plus extended bit distinguishes both modifiers and
        // both Enter keys. Keep the original symbol through key repeats.
        unsigned int id = (l >> 16) & 511;
        if (!id) id = (unsigned int)w;
        if (down && !keys[id]) keys[id] = keysym((UINT)w, l);
        if (keys[id]) emit((input_event){.kind=KEYBOARD, .key=keys[id], .down=down});
        if (!down) keys[id] = 0;
        return 0;
    }
    case WM_MOUSEMOVE: case WM_MOUSEWHEEL:
    case WM_LBUTTONUP: case WM_LBUTTONDOWN:
    case WM_MBUTTONUP: case WM_MBUTTONDOWN:
    case WM_RBUTTONUP: case WM_RBUTTONDOWN: {
        POINT pt = {GET_X_LPARAM(l), GET_Y_LPARAM(l)};
        if (msg == WM_MOUSEWHEEL) {
            ScreenToClient(hwnd, &pt);
            wheel += GET_WHEEL_DELTA_WPARAM(w);
            while (wheel >= WHEEL_DELTA || wheel <= -WHEEL_DELTA) {
                int bit = wheel > 0 ? 8 : 16;
                wheel += wheel > 0 ? -WHEEL_DELTA : WHEEL_DELTA;
                emit((input_event){POINTER, 0, buttons | bit, pt.x, pt.y, 0});
                emit((input_event){POINTER, 0, buttons, pt.x, pt.y, 0});
            }
            return 0;
        }
        switch (msg) {
        case WM_LBUTTONDOWN: buttons |= 1; break;
        case WM_MBUTTONDOWN: buttons |= 2; break;
        case WM_RBUTTONDOWN: buttons |= 4; break;
        case WM_LBUTTONUP: buttons &= ~1; break;
        case WM_MBUTTONUP: buttons &= ~2; break;
        case WM_RBUTTONUP: buttons &= ~4; break;
        }
        if (buttons && GetCapture() != hwnd) SetCapture(hwnd);
        if (!buttons && GetCapture() == hwnd) ReleaseCapture();
        emit((input_event){POINTER, 0, buttons, pt.x, pt.y, 0});
        return 0;
    }
    }
    return DefWindowProcW(hwnd,msg,w,l);
}

int desktop_open(int width, int height) {
    // The viewer owns its UI thread. Use physical pixels across monitors.
    typedef HANDLE (WINAPI *set_dpi_context)(HANDLE);
    FARPROC proc = GetProcAddress(GetModuleHandleW(L"user32.dll"), "SetThreadDpiAwarenessContext");
    set_dpi_context setDpi;
    memcpy(&setDpi, &proc, sizeof(setDpi));
    if (!setDpi || !setDpi(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2)) SetProcessDPIAware();
    WNDCLASSW cls = {.lpfnWndProc=procedure, .hInstance=GetModuleHandleW(NULL),
        .lpszClassName=L"ContainDesktop", .hIcon=LoadIconW(NULL, MAKEINTRESOURCEW(32512))};
    if (!RegisterClassW(&cls)) return 0;
    bitmap.bmiHeader = (BITMAPINFOHEADER){.biSize=sizeof(BITMAPINFOHEADER),
        .biWidth=width, .biHeight=-height, .biPlanes=1, .biBitCount=32, .biCompression=BI_RGB};
    RECT r = {0,0,width,height};
    AdjustWindowRect(&r, WS_OVERLAPPEDWINDOW, FALSE);
    window = CreateWindowExW(0, cls.lpszClassName, L"contain", WS_OVERLAPPEDWINDOW,
        CW_USEDEFAULT, CW_USEDEFAULT, min(r.right-r.left, GetSystemMetrics(SM_CXSCREEN)),
        min(r.bottom-r.top, GetSystemMetrics(SM_CYSCREEN)-64), NULL,NULL,cls.hInstance,NULL);
    if (!window) return 0;
    return 1;
}

input_event desktop_poll(void) {
    MSG msg;
    while (head == tail && PeekMessageW(&msg,NULL,0,0,PM_REMOVE)) {
        if (msg.message == WM_QUIT) return (input_event){.kind=QUIT};
        if (synthetic_ctrl(&msg)) {
            altgr = 1;
            continue;
        }
        DispatchMessageW(&msg);
    }
    if (head != tail) {
        input_event e = events[head++];
        if (head == tail) head = tail = 0;
        return e;
    }
    if (repaint) {
        repaint = 0;
        return (input_event){.kind=EXPOSE};
    }
    return (input_event){0};
}

int desktop_cursor(void *pixels, int width, int height, int x, int y) {
    HCURSOR next = NULL;
    if (pixels) {
        BITMAPINFO info = {0};
        info.bmiHeader = (BITMAPINFOHEADER){.biSize=sizeof(BITMAPINFOHEADER),
            .biWidth=width, .biHeight=-height, .biPlanes=1, .biBitCount=32, .biCompression=BI_RGB};
        void *bits;
        HBITMAP color = CreateDIBSection(NULL, &info, DIB_RGB_COLORS, &bits, NULL, 0);
        if (!color) return 0;
        memcpy(bits, pixels, width*height*4);
        // The AND mask also handles fully transparent shapes.
        BYTE mask[256*32] = {0};
        int stride = ((width+15)/16)*2;
        for (int i=0; i<width*height; i++)
            if (!((BYTE*)pixels)[4*i+3]) mask[(i/width)*stride+(i%width)/8] |= 128 >> ((i%width)%8);
        HBITMAP mono = CreateBitmap(width, height, 1, 1, mask);
        if (mono) {
            ICONINFO icon = {FALSE, (DWORD)x, (DWORD)y, mono, color};
            next = (HCURSOR)CreateIconIndirect(&icon);
            DeleteObject(mono);
        }
        DeleteObject(color);
        if (!next) return 0;
    }
    HCURSOR old = cursor;
    cursor = next;
    POINT pt;
    RECT r;
    if (GetCursorPos(&pt) && WindowFromPoint(pt) == window &&
        ScreenToClient(window,&pt) && GetClientRect(window,&r) && PtInRect(&r,pt))
        SetCursor(cursor);
    if (old) DestroyCursor(old);
    return 1;
}

void desktop_area(int *width, int *height) {
    RECT client = {0};
    if (!IsIconic(window)) GetClientRect(window, &client);
    *width = client.right;
    *height = client.bottom;
}

int desktop_draw(void *pixels, int width, int height, int left, int top,
                 int dw, int dh, int x, int y, int w, int h) {
    bitmap.bmiHeader.biWidth = width;
    bitmap.bmiHeader.biHeight = -height;
    if (!IsWindowVisible(window)) ShowWindow(window, SW_SHOWNORMAL);
    RECT client;
    if (!GetClientRect(window,&client)) return 0;
    HDC dc = GetDC(window);
    if (!dc) return 0;
    int rows;
    int exact = client.right == width && client.bottom == height && dw == width && dh == height;
    RECT region = {x, y, x+w, y+h};
    if (!exact) {
        // Keep the sampling origin fixed across clipped, filtered blits.
        // Include neighboring pixels covered by the filter.
        region = (RECT){left+x*dw/width-2, top+y*dh/height-2,
                        left+(x+w)*dw/width+3, top+(y+h)*dh/height+3};
    }
    int full = w == width && h == height;
    if (!RectVisible(dc, &region)) {
        ReleaseDC(window,dc);
        return 1;
    }
    if (exact) {
        // A top-down DIB starting at the first changed row. Keep the
        // original stride and transfer only the damaged columns.
        BITMAPINFO band = bitmap;
        band.bmiHeader.biHeight = -h;
        rows = SetDIBitsToDevice(dc,x,y,w,h,x,0,0,h,(BYTE*)pixels+4*y*width,&band,DIB_RGB_COLORS);
        if (!rows && !full) {
            rows = SetDIBitsToDevice(dc,0,0,width,height,0,0,0,height,pixels,&bitmap,DIB_RGB_COLORS);
        }
    } else {
        if (full) {
            PatBlt(dc,0,0,client.right,top,BLACKNESS);
            PatBlt(dc,0,top+dh,client.right,client.bottom-top-dh,BLACKNESS);
            PatBlt(dc,0,top,left,dh,BLACKNESS);
            PatBlt(dc,left+dw,top,client.right-left-dw,dh,BLACKNESS);
        } else {
            IntersectClipRect(dc,region.left,region.top,region.right,region.bottom);
        }
        SetStretchBltMode(dc,HALFTONE);
        SetBrushOrgEx(dc,0,0,NULL);
        rows = StretchDIBits(dc,left,top,dw,dh,0,0,width,height,
                             pixels,&bitmap,DIB_RGB_COLORS,SRCCOPY);
    }
    ReleaseDC(window,dc);
    return rows != 0 && rows != (int)GDI_ERROR;
}

void desktop_close(void) {
    DestroyWindow(window);
    if (cursor) DestroyCursor(cursor);
}
