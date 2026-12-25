--[[--
Emoji as pictures.

The helper writes emoji as :names:, because KOReader's fonts can't draw them.
Here each name is replaced by one ideograph (as wide as it's tall, and lines can
break around it, like emoji), which isn't drawn: the picture goes in its place.
The pictures come from emoji/emoji.pack, made by helper/tools/build_emoji_pack.py;
without it, or for a name it doesn't have, the names stay.

@module koplugin.signal.emoji
]]

local RenderImage = require("ui/renderimage")
local Screen = require("device").screen
local TextBoxWidget = require("ui/widget/textboxwidget")
local TextWidget = require("ui/widget/textwidget")
local ffi = require("ffi")
local logger = require("logger")
local Core = require("sig_core")

local Emoji = {}

local PLACEHOLDER = "口"
local MAX_CACHED = 400

local index -- name -> { offset, length }; false: there's no pack
local cache, cached = {}, 0

local function packPath(ext)
    return Core.plugin_path .. "/emoji/emoji." .. ext
end

local function loadIndex()
    if index ~= nil then return index end
    index = false
    local f = io.open(packPath("idx"), "r")
    if not f then return index end
    local text = f:read("*a")
    f:close()
    index = {}
    for name, offset, length in text:gmatch("([^\t\n]+)\t(%d+)\t(%d+)\n") do
        index[name] = { tonumber(offset), tonumber(length) }
    end
    return index
end

--- Is there anything to draw emoji with?
function Emoji.available()
    return loadIndex() and TextWidget.use_xtext and true or false
end

local function enabled()
    return Core:get("emoji_pictures", true) and Emoji.available()
end

--- Finds the emoji names in a text. Returns nil if there are none, or
-- { text = with placeholders, [character number] = name, count =, only = nothing but emoji }.
function Emoji.parse(text)
    if not text or not text:find(":", 1, true) or not enabled() then return end
    local out, found = {}, { count = 0 }
    local chars = 0
    local rest = false
    local function plain(s)
        if s == "" then return end
        table.insert(out, s)
        chars = chars + select(2, s:gsub("[^\128-\191]", ""))
        if s:find("%S") then rest = true end
    end
    local pos = 1
    while true do
        local from = text:find(":", pos, true)
        if not from then break end
        local name = text:match("^:([^%s:]+):", from)
        if name and index[name] then
            plain(text:sub(pos, from - 1))
            table.insert(out, PLACEHOLDER)
            chars = chars + 1
            found[chars] = name
            found.count = found.count + 1
            pos = from + #name + 2
        else
            plain(text:sub(pos, from))
            pos = from + 1
        end
    end
    if found.count == 0 then return end
    plain(text:sub(pos))
    found.text = table.concat(out)
    found.only = not rest
    return found
end

-- On an inverted screen a picture has to be drawn inverted. MuPDF's colors are
-- already multiplied by the alpha, so the opposite of a color is alpha - color.
local function invert(bb)
    local gray = pcall(function() return bb:getPixelP(0, 0)[0].a end)
    for y = 0, bb:getHeight() - 1 do
        for x = 0, bb:getWidth() - 1 do
            local p = bb:getPixelP(x, y)
            if gray then
                p[0].a = p[0].alpha - math.min(p[0].a, p[0].alpha)
            else
                p[0].r = p[0].alpha - math.min(p[0].r, p[0].alpha)
                p[0].g = p[0].alpha - math.min(p[0].g, p[0].alpha)
                p[0].b = p[0].alpha - math.min(p[0].b, p[0].alpha)
            end
        end
    end
end

local function picture(name, size)
    local key = name .. "|" .. size .. (Screen.night_mode and "n" or "")
    if cache[key] ~= nil then return cache[key] end
    if cached >= MAX_CACHED then cache, cached = {}, 0 end
    local bb = false
    local f = io.open(packPath("pack"), "rb")
    if f then
        local entry = index[name]
        f:seek("set", entry[1])
        local data = f:read(entry[2])
        f:close()
        if data and #data == entry[2] then
            bb = RenderImage:renderImageData(ffi.cast("const char*", data), #data, false, size, size) or false
        end
    end
    if bb and Screen.night_mode then invert(bb) end
    if not bb then logger.warn("signal: no picture for", name) end
    cache[key] = bb
    cached = cached + 1
    return bb
end

--- Draws an emoji in the place of a placeholder that's width wide.
local function draw(bb, name, x, baseline, width)
    local size = math.floor(width)
    if size < 4 then return end
    local pic = picture(name, size)
    if not pic then return end
    -- like an ideograph: a little below the baseline
    local y = baseline - math.floor(size * 0.86)
    if Screen.sw_dithering then
        bb:ditherpmulalphablitFrom(pic, x, y, 0, 0, size, size)
    else
        bb:pmulalphablitFrom(pic, x, y, 0, 0, size, size)
    end
end

-- TextWidget: one line. Its placeholders become spaces that keep their width.
local function paintLine(self, bb, x, y)
    self:updateSize()
    if self._is_empty then return end
    if not self._xshaping then
        self._xshaping = self._xtext:shapeLine(self._shape_start, self._shape_end, self._shape_idx_to_substitute_with_ellipsis)
        self._pictures = {}
        local pen_x = 0
        local space
        for _, glyph in ipairs(self._xshaping) do
            local name = self._emoji[glyph.text_index]
            if name and glyph.text_index ~= self._shape_idx_to_substitute_with_ellipsis then
                if not space then
                    local sp = require("libs/libkoreader-xtext").new(" ", self.face)
                    sp:measure()
                    space = sp:shapeLine(1, 1)[1]
                    sp:free()
                end
                table.insert(self._pictures, { name = name, x = pen_x, width = glyph.x_advance })
                glyph.glyph, glyph.font_num = space.glyph, space.font_num
            end
            pen_x = pen_x + glyph.x_advance
        end
    end
    TextWidget.paintTo(self, bb, x, y)
    for _, p in ipairs(self._pictures) do
        draw(bb, p.name, x + p.x, y + (self.forced_baseline or self._baseline_h), p.width)
    end
end

-- TextBoxWidget: several lines, drawn beforehand in a buffer of its own.
local function eachPicture(self, fn)
    local first = self.virtual_line_num
    for i = first, math.min(#self.vertical_string_list, first + self.lines_per_page - 1) do
        local line = self.vertical_string_list[i]
        for _, glyph in ipairs(line.xglyphs or {}) do
            local name = self._emoji[glyph.text_index]
            if name and glyph.text_index ~= line.idx_to_substitute_with_ellipsis then
                fn(glyph, name, (i - first) * self.line_height_px + self.line_glyph_baseline)
            end
        end
    end
end

local function paintBox(self, bb, x, y)
    TextBoxWidget.paintTo(self, bb, x, y)
    eachPicture(self, function(glyph, name, baseline)
        draw(bb, name, x + math.floor(glyph.x0), y + baseline, glyph.x_advance)
    end)
end

--- Makes a text widget that shows parsed.text draw the emoji.
function Emoji.attach(widget, parsed)
    if not parsed or not widget or widget.text ~= parsed.text then return end
    widget._emoji = parsed
    if widget.vertical_string_list then
        eachPicture(widget, function(glyph) glyph.no_drawing = true end)
        widget:free(false)
        widget:_renderText(widget.virtual_line_num, widget.virtual_line_num + widget.lines_per_page - 1)
        widget.paintTo = paintBox
    else
        widget._xshaping = nil
        widget.paintTo = paintLine
    end
end

--- Like class:new(options), for TextWidget and TextBoxWidget, with emoji in
-- options.text. The second result tells if there are any.
function Emoji.new(class, options)
    local parsed = Emoji.parse(options.text)
    if not parsed then return class:new(options), false end
    options.text = parsed.text
    local widget = class:new(options)
    Emoji.attach(widget, parsed)
    return widget, true
end

--- For KOReader's own widgets: give them Emoji.plain(text) as their text, and
-- call this with the same text to have the emoji drawn wherever they show it.
function Emoji.decorate(widget, text)
    local parsed = Emoji.parse(text)
    if not parsed then return end
    local function walk(w, depth)
        if type(w) ~= "table" or depth > 12 then return end
        if w.text == parsed.text and (w.vertical_string_list or w.updateSize) then
            Emoji.attach(w, parsed)
        end
        for _, child in ipairs(w) do walk(child, depth + 1) end
    end
    walk(widget, 0)
end

function Emoji.plain(text)
    local parsed = Emoji.parse(text)
    return parsed and parsed.text or text
end

--- Shows a ButtonDialog whose title and buttons may have emoji.
function Emoji.showDialog(options)
    local ButtonDialog = require("ui/widget/buttondialog")
    local UIManager = require("ui/uimanager")
    local title = options.title
    options.title = Emoji.plain(title)
    local labels = {}
    for _, row in ipairs(options.buttons) do
        for _, button in ipairs(row) do
            local parsed = Emoji.parse(button.text)
            if parsed then
                button.id = button.id or button.text
                labels[button.id] = button.text
                button.text = parsed.text
                if parsed.count <= 1 then button.font_size = 28 end -- the picture is all there is
            end
        end
    end
    local dialog = ButtonDialog:new(options)
    if options.title ~= title then Emoji.decorate(dialog, title) end
    for id, text in pairs(labels) do Emoji.decorate(dialog:getButtonById(id), text) end
    UIManager:show(dialog)
    if Core:needsColorRefresh() and (next(labels) or options.title ~= title) then
        UIManager:setDirty(nil, function() return "[partial]", dialog.movable.dimen, true end)
    end
    return dialog
end

return Emoji
